/*
management-interface - Web based management of Raspberry Pis over WiFi
Copyright (C) 2018, The Cacophony Project

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program. If not, see <http://www.gnu.org/licenses/>.
*/

package api

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	goapi "github.com/TheCacophonyProject/go-api"
	goconfig "github.com/TheCacophonyProject/go-config"
	"github.com/TheCacophonyProject/go-utils/logging"
	"github.com/TheCacophonyProject/go-utils/saltutil"
	signalstrength "github.com/TheCacophonyProject/management-interface/signal-strength"
	saltrequester "github.com/TheCacophonyProject/salt-updater"
	"github.com/godbus/dbus"
	"github.com/gorilla/mux"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/TheCacophonyProject/event-reporter/v3/eventclient"
	"github.com/TheCacophonyProject/trap-controller/trapdbusclient"

	netmanagerclient "github.com/TheCacophonyProject/rpi-net-manager/netmanagerclient"
)

var log *logging.Logger

const (
	cptvGlob            = "*.cptv"
	aacGlob             = "*.aac"
	failedUploadsFolder = "failed-uploads"
	rebootDelay         = time.Second * 5
	apiVersion          = 9
)

type ManagementAPI struct {
	config       *goconfig.Config
	router       *mux.Router
	hotspotTimer *time.Ticker
	recordingDir string
	appVersion   string

	// KeepAwake keeps the camera and its hotspot on. Every API request does this, and a
	// stream that stays open, such as the trap status, calls it every so often.
	KeepAwake func()
}

func NewAPI(router *mux.Router, config *goconfig.Config, appVersion string, l *logging.Logger) (*ManagementAPI, error) {
	log = l
	thermalRecorder := goconfig.DefaultThermalRecorder()
	if err := config.Unmarshal(goconfig.ThermalRecorderKey, &thermalRecorder); err != nil {
		return nil, err
	}

	return &ManagementAPI{
		config:       config,
		router:       router,
		recordingDir: thermalRecorder.OutputDir,
		appVersion:   appVersion,
	}, nil
}

func (api *ManagementAPI) StopHotspotTimer() {
	if api.hotspotTimer != nil {
		api.hotspotTimer.Stop()
	}
}

func checkIsConnectedToNetworkWithRetries() (string, error) {
	// Try to get the current network name
	var ssid string
	var err error
	for i := 0; i < 5; i++ {
		ssid, err = getCurrentWifiNetwork()
		if err == nil {
			break
		}
		time.Sleep(1 * time.Second)
	}
	return ssid, err
}

func (api *ManagementAPI) ManageHotspot() {
	// Check if we are connected to a network
	ssid, err := checkIsConnectedToNetworkWithRetries()
	if err != nil {
		log.Printf("Error checking if connected to network: %v", err)
	}
	if ssid != "" {
		log.Printf("Connected to network: %s", ssid)
		return
	}

	if err := netmanagerclient.EnableHotspot(true); err != nil {
		log.Println("Failed to initialise hotspot:", err)
		if err := netmanagerclient.EnableWifi(true); err != nil {
			log.Println("Failed to stop hotspot:", err)
		}
		return
	}
	netmanagerclient.KeepHotspotOnFor(60 * 5)
}

func (api *ManagementAPI) GetVersion(w http.ResponseWriter, r *http.Request) {
	data := map[string]interface{}{
		"apiVersion": apiVersion,
		"appVersion": api.appVersion,
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(data)
}

func readFile(file string) string {
	if runtime.GOOS == "windows" {
		return ""
	}

	// The /etc/salt/minion_id file contains the ID.
	out, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	return string(out)
}

// Return the time of the last salt update.
func getLastSaltUpdate() string {
	timeStr := strings.TrimSpace(readFile("/etc/cacophony/last-salt-update"))
	if timeStr == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, timeStr)
	if err != nil {
		return ""
	}
	return t.Format("2006-01-02 15:04:05")
}

// GetDeviceInfo returns information about this device
func (api *ManagementAPI) GetDeviceInfo(w http.ResponseWriter, r *http.Request) {
	var device goconfig.Device
	if err := api.config.Unmarshal(goconfig.DeviceKey, &device); err != nil {
		log.Printf("/device-info failed: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "failed to read device config\n")
		return
	}

	type deviceInfo struct {
		ServerURL   string `json:"serverURL"`
		GroupName   string `json:"groupname"`
		Devicename  string `json:"devicename"`
		DeviceID    int    `json:"deviceID"`
		SaltID      string `json:"saltID"`
		LastUpdated string `json:"lastUpdated"`
		Type        string `json:"type"`
	}
	info := deviceInfo{
		ServerURL:   device.Server,
		GroupName:   device.Group,
		Devicename:  device.Name,
		DeviceID:    device.ID,
		SaltID:      strings.TrimSpace(readFile("/etc/salt/minion_id")),
		LastUpdated: getLastSaltUpdate(),
		Type:        getDeviceType(),
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(info)
}

// GetRecordings returns a list of recordings in a array.
func (api *ManagementAPI) GetRecordings(w http.ResponseWriter, r *http.Request) {
	log.Println("get recordings")
	names := getCptvNames(api.recordingDir)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(names)
}

func (api *ManagementAPI) GetSignalStrength(w http.ResponseWriter, r *http.Request) {
	sig, err := signalstrength.Run()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "failed to connect to modem\n")
		return
	}
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, strconv.Itoa(sig))
}

// GetRecording downloads a recordings
func (api *ManagementAPI) GetRecording(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["id"]
	path := getRecordingPath(name, api.recordingDir)
	if path == "" {
		http.Error(w, "file not found\n", http.StatusBadRequest)
		return
	}

	ct := "application/octet-stream"
	switch filepath.Ext(name) {
	case ".cptv":
		ct = "application/x-cptv"
	case ".mp3":
		ct = "audio/mp4"
	}
	sendFile(w, r, path, name, ct)
}

func sendFile(w http.ResponseWriter, r *http.Request, path, name, contentType string) {
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		log.Println(err)
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		log.Println(err)
		return
	}

	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	w.Header().Set("Content-Type", contentType)
	// This enables zero-copy where possible + proper Content-Length + Range
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

// DeleteRecording deletes the given recording file id
func (api *ManagementAPI) DeleteRecording(w http.ResponseWriter, r *http.Request) {
	recordingName := mux.Vars(r)["id"]
	recPath := getRecordingPath(recordingName, api.recordingDir)
	if recPath == "" {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "recording file not found\n")
		return
	}

	metaFile := strings.TrimSuffix(recPath, filepath.Ext(recPath)) + ".txt"
	if _, err := os.Stat(metaFile); !os.IsNotExist(err) {
		log.Printf("deleting meta '%s'", metaFile)
		os.Remove(metaFile)
	}
	log.Printf("delete recording '%s'", recPath)
	err := os.Remove(recPath)
	if os.IsNotExist(err) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "recording file not found\n")
		return
	} else if err != nil {
		log.Println(err)
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "failed to delete file")
		return
	}
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, "recording file deleted")
}

// TakeSnapshot will request a new snapshot to be taken by thermal-recorder
func (api *ManagementAPI) TakeSnapshot(w http.ResponseWriter, r *http.Request) {
	conn, err := dbus.SystemBus()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	recorder := conn.Object("org.cacophony.thermalrecorder", "/org/cacophony/thermalrecorder")
	err = recorder.Call("org.cacophony.thermalrecorder.TakeSnapshot", 0).Err
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
}

func (api *ManagementAPI) TakeHighPowerTestRecording() error {
	conn, err := dbus.SystemBus()
	if err != nil {
		return err
	}
	recorder := conn.Object("org.cacophony.thermalrecorder", "/org/cacophony/thermalrecorder")
	err = recorder.Call("org.cacophony.thermalrecorder.TakeTestRecording", 0).Err
	return err
}

// TakeSnapshotRecording will request a new snapshot recording to be taken by thermal-recorder
func (api *ManagementAPI) TakeSnapshotRecording(w http.ResponseWriter, r *http.Request) {
	thermalRecorder := goconfig.DefaultThermalRecorder()
	if err := api.config.Unmarshal(goconfig.ThermalRecorderKey, &thermalRecorder); err != nil {
		serverError(&w, err)
		return
	}
	// Low and medium power modes both use low power mode.
	if thermalRecorder.UseLowPowerMode {
		api.TakeLowPowerTestThermalRecording(w, r)
		return
	}
	err := api.TakeHighPowerTestRecording()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
}

// Reregister can change the devices name and group
func (api *ManagementAPI) Reregister(w http.ResponseWriter, r *http.Request) {
	group := r.FormValue("group")
	name := r.FormValue("name")
	if group == "" && name == "" {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "must set name or group\n")
		return
	}
	apiClient, err := goapi.New()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, fmt.Sprintf("failed to get api client for device: %s", err.Error()))
		return
	}
	if group == "" {
		group = apiClient.GroupName()
	}
	if name == "" {
		name = apiClient.DeviceName()
	}

	log.Printf("renaming with name: '%s' group: '%s'", name, group)
	if err := apiClient.Reregister(name, group, randString(20)); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, err.Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}

// Reregister can change the devices name and group
func (api *ManagementAPI) ReregisterAuthorized(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Group          string `json:"newGroup"`
		Name           string `json:"newName"`
		AuthorizedUser string `json:"authorizedUser"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		badRequest(&w, err)
		return
	}

	if req.Group == "" && req.Name == "" {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "must set name or group\n")
		return
	}
	apiClient, err := goapi.New()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, fmt.Sprintf("failed to get api client for device: %s", err.Error()))
		return
	}
	if req.Group == "" {
		req.Group = apiClient.GroupName()
	}
	if req.Name == "" {
		req.Name = apiClient.DeviceName()
	}

	if err := apiClient.ReRegisterByAuthorized(req.Name, req.Group, randString(20), req.AuthorizedUser); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, err.Error())
		return
	}

	if err := api.config.Reload(); err != nil {
		serverError(&w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// Reboot will reboot the device after a delay so a response can be sent back
func (api *ManagementAPI) Reboot(w http.ResponseWriter, r *http.Request) {
	go func() {
		log.Printf("device rebooting in %s seconds", rebootDelay)
		time.Sleep(rebootDelay)
		log.Println("rebooting")
		log.Println(exec.Command("/sbin/reboot").Run())
	}()
	w.WriteHeader(http.StatusOK)
}

// Comms types that need thermal-motion to run the classifier and postprocess tracks.
var postProcessingComms = []string{"at-esl"}

// Comms types that work in low power mode, any other comms type needs medium or high power.
var lowPowerComms = []string{"at-esl"}

// ensureThermalMotionForComms enables run-classifier in the thermal-motion
// section when comms is enabled, with postprocess only enabled when comms-out is
// set to a type that requires it. When comms is disabled both are turned off.
func (api *ManagementAPI) ensureThermalMotionForComms(newConfig map[string]any) {
	comms, ok := newConfig[goconfig.CommsKey].(map[string]any)
	if !ok {
		return
	}
	enable, _ := comms["enable"].(bool)
	commsOut, _ := comms["comms-out"].(string)
	postProcess := slices.Contains(postProcessingComms, commsOut)

	// Only the keys set here are changed, the rest of the section is kept.
	thermalMotion, ok := newConfig[goconfig.ThermalMotionKey].(map[string]any)
	if !ok {
		thermalMotion = map[string]any{}
	}
	if !enable {
		thermalMotion["run-classifier"] = false
		thermalMotion["postprocess"] = false
		log.Info("comms is disabled, disabling run-classifier and postprocess in thermal-motion")
	} else if postProcess {
		thermalMotion["run-classifier"] = true
		thermalMotion["postprocess"] = true
		log.Infof("comms-out is %s, enabling run-classifier and postprocess in thermal-motion", commsOut)
	} else {
		thermalMotion["run-classifier"] = true
		thermalMotion["postprocess"] = false
		log.Infof("comms-out is %s, enabling run-classifier and disabling postprocess in thermal-motion", commsOut)
	}
	newConfig[goconfig.ThermalMotionKey] = thermalMotion
}

// ensureClassifierForPostProcess enables run-classifier in the thermal-motion
// section when postprocess is enabled, as postprocessing needs classified tracks.
func ensureClassifierForPostProcess(newConfig map[string]any) {
	thermalMotion, ok := newConfig[goconfig.ThermalMotionKey].(map[string]any)
	if !ok {
		return
	}
	if postProcess, ok := thermalMotion["postprocess"].(bool); ok && postProcess {
		thermalMotion["run-classifier"] = true
	}
}

// ensureLowPowerForInstantClassify enables use-low-power-mode in the
// thermal-recorder section when instant-classify is enabled, as instant
// classify requires low power mode.
func ensureLowPowerForInstantClassify(newConfig map[string]any) {
	thermalRecorder, ok := newConfig[goconfig.ThermalRecorderKey].(map[string]any)
	if !ok {
		return
	}
	if instantClassify, ok := thermalRecorder["instant-classify"].(bool); ok && instantClassify {
		thermalRecorder["use-low-power-mode"] = true
	}
}

// ensurePowerModeForComms switches the thermal recorder from low power to medium
// power when comms is enabled, as trap comms only works in medium or high power
// unless the comms type is in lowPowerComms.
func (api *ManagementAPI) ensurePowerModeForComms(newConfig map[string]any) {
	comms, ok := newConfig[goconfig.CommsKey].(map[string]any)
	if !ok {
		return
	}
	if enable, ok := comms["enable"].(bool); !ok || !enable {
		return
	}
	if commsOut, _ := comms["comms-out"].(string); slices.Contains(lowPowerComms, commsOut) {
		return
	}

	// Use the requested power mode, falling back to the existing config for
	// anything not in the request. Only the keys set here are changed.
	var existing goconfig.ThermalRecorder
	if err := api.config.Unmarshal(goconfig.ThermalRecorderKey, &existing); err != nil {
		log.Errorf("Error reading thermal-recorder config: %v", err)
		return
	}
	thermalRecorder, ok := newConfig[goconfig.ThermalRecorderKey].(map[string]any)
	if !ok {
		thermalRecorder = map[string]any{}
	}
	lowPower, ok := thermalRecorder["use-low-power-mode"].(bool)
	if !ok {
		lowPower = existing.UseLowPowerMode
	}
	instantClassify, ok := thermalRecorder["instant-classify"].(bool)
	if !ok {
		instantClassify = existing.InstantClassify
	}
	if !lowPower || instantClassify {
		return
	}
	thermalRecorder["instant-classify"] = true
	newConfig[goconfig.ThermalRecorderKey] = thermalRecorder
	log.Info("comms is enabled, switching thermal-recorder from low power to medium power mode")
}

// ensureSidekickPowerMode adjusts a power mode set by sidekick to suit comms:
//   - low power mode off without comms becomes medium power (low power mode with
//     instant classify).
//   - low power mode on without comms turns off instant classify (low power).
//   - without comms run-classifier and postprocess are turned off, with comms
//     run-classifier is turned on.
//   - low power mode on with comms that isn't in lowPowerComms also turns on
//     instant classify, as that comms needs medium or high power.
//   - comms in postProcessingComms turns on run-classifier and postprocess in
//     thermal-motion, with low power mode off becoming medium power and low
//     power mode on turning off instant classify (low power).
func (api *ManagementAPI) ensureSidekickPowerMode(newConfig map[string]any) {
	requestComms, commsInRequest := newConfig[goconfig.CommsKey].(map[string]any)

	// Use low power mode from the request, falling back to the existing config
	// when only comms is being changed.
	thermalRecorder, ok := newConfig[goconfig.ThermalRecorderKey].(map[string]any)
	if !ok {
		thermalRecorder = map[string]any{}
	}
	lowPower, ok := thermalRecorder["use-low-power-mode"].(bool)
	if !ok {
		if !commsInRequest {
			return
		}
		var existing goconfig.ThermalRecorder
		if err := api.config.Unmarshal(goconfig.ThermalRecorderKey, &existing); err != nil {
			log.Errorf("Error reading thermal-recorder config: %v", err)
			return
		}
		lowPower = existing.UseLowPowerMode
	}
	// Only add thermal-recorder to the request if a rule below changes it.
	defer func() {
		if len(thermalRecorder) > 0 {
			newConfig[goconfig.ThermalRecorderKey] = thermalRecorder
		}
	}()

	// Use comms from the request, falling back to the existing config.
	var comms goconfig.Comms
	if err := api.config.Unmarshal(goconfig.CommsKey, &comms); err != nil {
		log.Errorf("Error reading comms config: %v", err)
		return
	}
	if commsInRequest {
		comms.Enable, _ = requestComms["enable"].(bool)
		if commsOut, ok := requestComms["comms-out"].(string); ok {
			comms.CommsOut = commsOut
		}
	}

	if !lowPower && !comms.Enable {
		thermalRecorder["use-low-power-mode"] = true
		thermalRecorder["instant-classify"] = true
		thermalMotion, ok := newConfig[goconfig.ThermalMotionKey].(map[string]any)
		if !ok {
			thermalMotion = map[string]any{}
		}
		thermalMotion["run-classifier"] = false
		thermalMotion["postprocess"] = false
		newConfig[goconfig.ThermalMotionKey] = thermalMotion
		log.Info("comms isn't enabled, switching thermal-recorder to medium power mode")
	} else if lowPower && !comms.Enable {
		thermalRecorder["instant-classify"] = false
		thermalMotion, ok := newConfig[goconfig.ThermalMotionKey].(map[string]any)
		if !ok {
			thermalMotion = map[string]any{}
		}
		thermalMotion["run-classifier"] = false
		thermalMotion["postprocess"] = false
		newConfig[goconfig.ThermalMotionKey] = thermalMotion
		log.Info("comms isn't enabled, switching thermal-recorder to low power mode")
	} else if lowPower && comms.Enable && !slices.Contains(lowPowerComms, comms.CommsOut) {
		thermalRecorder["instant-classify"] = true
		thermalMotion, ok := newConfig[goconfig.ThermalMotionKey].(map[string]any)
		if !ok {
			thermalMotion = map[string]any{}
		}
		thermalMotion["run-classifier"] = true
		thermalMotion["postprocess"] = false
		newConfig[goconfig.ThermalMotionKey] = thermalMotion
		log.Infof("comms-out is %s, switching thermal-recorder to medium power mode", comms.CommsOut)
	} else if !lowPower && comms.Enable && !slices.Contains(lowPowerComms, comms.CommsOut) {
		thermalMotion, ok := newConfig[goconfig.ThermalMotionKey].(map[string]any)
		if !ok {
			thermalMotion = map[string]any{}
		}
		thermalMotion["run-classifier"] = true
		thermalMotion["postprocess"] = false
		newConfig[goconfig.ThermalMotionKey] = thermalMotion
		log.Infof("comms-out is %s, enabling run-classifier and disabling postprocess in thermal-motion", comms.CommsOut)
	} else if comms.Enable && slices.Contains(postProcessingComms, comms.CommsOut) {
		// Sidekick's high power becomes medium power, and its low power stays low power.
		thermalRecorder["use-low-power-mode"] = true
		thermalRecorder["instant-classify"] = !lowPower
		thermalMotion, ok := newConfig[goconfig.ThermalMotionKey].(map[string]any)
		if !ok {
			thermalMotion = map[string]any{}
		}
		thermalMotion["run-classifier"] = true
		thermalMotion["postprocess"] = true
		newConfig[goconfig.ThermalMotionKey] = thermalMotion
		log.Infof("comms-out is %s, setting instant-classify to %v and enabling run-classifier and postprocess", comms.CommsOut, !lowPower)
	}
}

// reportSidekickPowerMode reverts the power mode reported to sidekick, which
// only knows about low power mode, the reverse of ensureSidekickPowerMode.
// Medium power (low power mode with instant classify) is reported as high
// power, unless comms is enabled with a type not in lowPowerComms, where it is
// what sidekick's low power mode is changed to. This only changes the response,
// not the config.
func reportSidekickPowerMode(values map[string]any) {
	thermalRecorder, ok := values[goconfig.ThermalRecorderKey].(*goconfig.ThermalRecorder)
	if !ok {
		return
	}
	comms, ok := values[goconfig.CommsKey].(*goconfig.Comms)
	if !ok {
		return
	}
	if comms.Enable && !slices.Contains(lowPowerComms, comms.CommsOut) {
		return
	}
	if thermalRecorder.UseLowPowerMode && thermalRecorder.InstantClassify {
		thermalRecorder.UseLowPowerMode = false
	}
}

// clientHeader is set by the management interface config page so its requests
// can be told apart from other clients such as sidekick. It can be faked, so
// don't rely on it for security.
const (
	clientHeader              = "X-Client"
	managementInterfaceClient = "management-interface"
)

// SetConfig is a way of writing new config to the device.
func (api *ManagementAPI) SetConfig(w http.ResponseWriter, r *http.Request) {
	fromManagementInterface := r.Header.Get(clientHeader) == managementInterfaceClient

	log.Infof("API request: SetConfig (from management interface: %v)", fromManagementInterface)
	newConfig := map[string]any{}

	section := r.FormValue("section")
	configRaw := r.FormValue("config")
	if section != "" {
		sectionsConfig := map[string]any{}
		err := json.Unmarshal([]byte(configRaw), &sectionsConfig)
		if err != nil {
			badRequest(&w, err)
			return
		}
		newConfig[section] = sectionsConfig
	} else {
		err := json.Unmarshal([]byte(configRaw), &newConfig)
		if err != nil {
			badRequest(&w, err)
			return
		}
	}
	if !fromManagementInterface {
		// Once sidekick is updated we can remove this
		api.ensureSidekickPowerMode(newConfig)
	} else {
		api.ensureThermalMotionForComms(newConfig)
		ensureClassifierForPostProcess(newConfig)
		ensureLowPowerForInstantClassify(newConfig)
		api.ensurePowerModeForComms(newConfig)
	}
	// After the above, which look at whether the comms section was given.
	moveLegacyTrapSettings(newConfig)

	if err := api.checkTrapProgram(newConfig); err != nil {
		badRequest(&w, err)
		return
	}

	log.Debugf("set config: %+v", newConfig)
	if err := api.config.SetMultipleSections(newConfig); err != nil {
		log.Printf("Error with SetFromMap: %s", err)
		badRequest(&w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// aiModeTrapProgram is the spool-py program where the camera enables the trap when it sees a
// target species. The camera can only do that in high power mode, where the Raspberry Pi is
// on and doing the recording.
const aiModeTrapProgram = 3

// checkTrapProgram refuses new config that sets the trap to AI Mode while the camera is in
// low power mode.
func (api *ManagementAPI) checkTrapProgram(newConfig map[string]any) error {
	trap, _ := newConfig[goconfig.TrapKey].(map[string]any)
	trapConfig, _ := trap["config"].(map[string]any)
	if program, _ := trapConfig["program"].(float64); program != aiModeTrapProgram {
		return nil
	}

	if err := api.config.Reload(); err != nil {
		return err
	}
	recorder := goconfig.DefaultThermalRecorder()
	if err := api.config.Unmarshal(goconfig.ThermalRecorderKey, &recorder); err != nil {
		return err
	}
	if recorder.UseLowPowerMode {
		return errors.New("the trap can't be set to AI Mode while the camera is in low power mode")
	}
	return nil
}

// GetConfig will return the config settings and the defaults
func (api *ManagementAPI) GetConfig(w http.ResponseWriter, r *http.Request) {
	fromManagementInterface := r.Header.Get(clientHeader) == managementInterfaceClient
	log.Infof("API request: GetConfig (from management interface: %v)", fromManagementInterface)
	if err := api.config.Reload(); err != nil {
		serverError(&w, err)
		return
	}

	defaults := goconfig.GetDefaults()
	defaults[goconfig.CommsKey] = newLegacyComms(goconfig.DefaultComms(), goconfig.DefaultTrap())
	defaultValues := map[string]interface{}{}
	for k, v := range defaults {
		defaultValues[toCamelCase(k)] = v
	}

	values, err := api.config.GetAllValues()
	if err != nil {
		serverError(&w, err)
		return
	}
	if !fromManagementInterface {
		// Once sidekick is updated we can remove this
		reportSidekickPowerMode(values)
	}
	// After the above, which reads the comms section as it is in the config.
	// The trap settings as they are used, with the defaults for what isn't set.
	trap := goconfig.DefaultTrap()
	if err := api.config.Unmarshal(goconfig.TrapKey, &trap); err != nil {
		serverError(&w, err)
		return
	}
	comms, ok := values[goconfig.CommsKey].(*goconfig.Comms)
	if !ok {
		serverError(&w, fmt.Errorf("unexpected comms config type %T", values[goconfig.CommsKey]))
		return
	}
	values[goconfig.CommsKey] = newLegacyComms(*comms, trap)

	configValuesCC := map[string]interface{}{}
	for k, v := range values {
		configValuesCC[toCamelCase(k)] = v
	}
	values = configValuesCC

	valuesAndDefaults := map[string]interface{}{
		"values":              values,
		"defaults":            defaultValues,
		"postProcessingComms": postProcessingComms,
		"lowPowerComms":       lowPowerComms,
	}

	jsonString, err := json.Marshal(valuesAndDefaults)
	if err != nil {
		serverError(&w, err)
		return
	}
	w.Write(jsonString)
}

func toCamelCase(s string) string {
	words := strings.FieldsFunc(s, func(r rune) bool {
		return r == '-' || r == '_'
	})
	c := cases.Title(language.English)
	for i := 1; i < len(words); i++ {
		words[i] = c.String(words[i])
	}
	return strings.Join(words, "")
}

// ClearConfigSection will delete the config from a section so the default values will be used.
func (api *ManagementAPI) ClearConfigSection(w http.ResponseWriter, r *http.Request) {
	section := r.FormValue("section")
	log.Info("API request: ClearConfigSection, section: ", section)

	if err := api.config.Unset(section); err != nil {
		serverError(&w, err)
	}
}

func (api *ManagementAPI) GetLocation(w http.ResponseWriter, r *http.Request) {
	var location goconfig.Location
	if err := api.config.Unmarshal(goconfig.LocationKey, &location); err != nil {
		serverError(&w, err)
		return
	}
	type Location struct {
		Latitude  float32 `json:"latitude"`
		Longitude float32 `json:"longitude"`
		Altitude  float32 `json:"altitude"`
		Accuracy  float32 `json:"accuracy"`
		Timestamp string  `json:"timestamp"`
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(Location{
		Latitude:  location.Latitude,
		Longitude: location.Longitude,
		Altitude:  location.Altitude,
		Accuracy:  location.Accuracy,
		Timestamp: location.Timestamp.UTC().Format(time.RFC3339),
	})
}

// SetLocation is for specifically writing to location setting.
func (api *ManagementAPI) SetLocation(w http.ResponseWriter, r *http.Request) {
	log.Println("update location")
	latitude, err := strconv.ParseFloat(r.FormValue("latitude"), 32)
	if err != nil {
		badRequest(&w, err)
		return
	}
	longitude, err := strconv.ParseFloat(r.FormValue("longitude"), 32)
	if err != nil {
		badRequest(&w, err)
		return
	}
	altitude, err := strconv.ParseFloat(r.FormValue("altitude"), 32)
	if err != nil {
		badRequest(&w, err)
		return
	}
	accuracy, err := strconv.ParseFloat(r.FormValue("accuracy"), 32)
	if err != nil {
		badRequest(&w, err)
		return
	}

	timeMillis, err := strconv.ParseInt(r.FormValue("timestamp"), 10, 64)
	if err != nil {
		badRequest(&w, err)
		return
	}

	location := goconfig.Location{
		Latitude:  float32(latitude),
		Longitude: float32(longitude),
		Accuracy:  float32(accuracy),
		Altitude:  float32(altitude),
		Timestamp: time.Unix(timeMillis/1000, 0),
	}

	if err := api.config.Set(goconfig.LocationKey, &location); err != nil {
		serverError(&w, err)
	}
}

func badRequest(w *http.ResponseWriter, err error) {
	(*w).WriteHeader(http.StatusBadRequest)
	io.WriteString(*w, err.Error())
}

func serverError(w *http.ResponseWriter, err error) {
	log.Printf("server error: %v", err)
	(*w).WriteHeader(http.StatusInternalServerError)
}

func getCptvNames(dir string) []string {
	matches, _ := filepath.Glob(filepath.Join(dir, cptvGlob))
	failedUploadMatches, _ := filepath.Glob(filepath.Join(dir, failedUploadsFolder, cptvGlob))
	matches = append(matches, failedUploadMatches...)
	names := make([]string, len(matches))
	for i, filename := range matches {
		names[i] = filepath.Base(filename)
	}
	return names
}

func getAacNames(dir string) []string {
	matches, _ := filepath.Glob(filepath.Join(dir, aacGlob))
	failedUploadMatches, _ := filepath.Glob(filepath.Join(dir, failedUploadsFolder, aacGlob))
	matches = append(matches, failedUploadMatches...)
	names := make([]string, len(matches))
	for i, filename := range matches {
		names[i] = filepath.Base(filename)
	}
	return names
}

func getRecordingPath(file, dir string) string {
	// Check that given file is a recording file on the device.
	paths := []string{
		filepath.Join(dir, file),
		filepath.Join(dir, failedUploadsFolder, file),
	}
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			return path
		}
	}
	return ""
}

// GetEventKeys will return an array of the event keys on the device
func (api *ManagementAPI) GetEventKeys(w http.ResponseWriter, r *http.Request) {
	log.Println("getting event keys")
	keys, err := eventclient.GetEventKeys()
	if err != nil {
		serverError(&w, err)
	}
	json.NewEncoder(w).Encode(keys)
}

// GetEvents takes an array of keys ([]uint64) and will return a JSON of the results.
func (api *ManagementAPI) GetEvents(w http.ResponseWriter, r *http.Request) {
	log.Println("getting events")
	keys, err := getListOfEvents(r)
	if err != nil {
		badRequest(&w, err)
		return
	}
	log.Printf("getting %d events", len(keys))
	events := map[uint64]interface{}{}
	for _, key := range keys {
		event, err := eventclient.GetEvent(key)
		if err != nil {
			events[key] = map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("error getting event '%d': %v", key, err),
			}
		} else {
			events[key] = map[string]interface{}{
				"success": true,
				"event":   event,
			}
		}
	}

	json.NewEncoder(w).Encode(events)
}

// DeleteEvent takes an array of event keys ([]uint64) and will delete all given events.
func (api *ManagementAPI) DeleteEvents(w http.ResponseWriter, r *http.Request) {
	log.Println("deleting events")
	keys, err := getListOfEvents(r)
	if err != nil {
		badRequest(&w, err)
		return
	}
	log.Printf("deleting %d events", len(keys))
	for _, key := range keys {
		if err := eventclient.DeleteEvent(key); err != nil {
			serverError(&w, err)
			return
		}
	}
}

// Trigger trap
func (api *ManagementAPI) TriggerTrap(w http.ResponseWriter, r *http.Request) {
	log.Println("triggering trap")

	if err := trapdbusclient.TriggerTrap(map[string]interface{}{"test": true}); err != nil {
		badRequest(&w, err)
		return
	}
}

const (
	trapDbusName = "org.cacophony.trap"
	trapDbusPath = "/org/cacophony/trap"
)

func getTrapDbus() (dbus.BusObject, error) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return nil, err
	}
	return conn.Object(trapDbusName, trapDbusPath), nil
}

// callTrap makes a call to the trap DBus service, writing the reason for any failure to
// the response so it can be shown to the user.
func callTrap(w *http.ResponseWriter, method string, args ...interface{}) {
	if storeTrapCall(w, method, nil, args...) {
		(*w).WriteHeader(http.StatusOK)
	}
}

// storeTrapCall makes a call to the trap DBus service, storing what it returns in out.
// It returns false after writing the reason for a failure to the response.
func storeTrapCall(w *http.ResponseWriter, method string, out []any, args ...any) bool {
	trapDbus, err := getTrapDbus()
	if err != nil {
		log.Printf("failed to connect to DBus: %v", err)
		serverError(w, err)
		return false
	}

	if err := trapDbus.Call(trapDbusName+"."+method, 0, args...).Store(out...); err != nil {
		log.Printf("trap %s failed: %v", method, err)
		badRequest(w, trapCallError(err))
		return false
	}
	return true
}

// errTrapServiceNotRunning is why a trap call fails when tc2-hat-comms hasn't started the
// trap service, such as while it is starting or when comms isn't set to trap-control.
var errTrapServiceNotRunning = errors.New("trap service is not running, check that comms is set to trap-control")

// trapCallError gives the reason a call to the trap DBus service failed, for the user.
func trapCallError(err error) error {
	var dbusErr dbus.Error
	if errors.As(err, &dbusErr) && dbusErr.Name == "org.freedesktop.DBus.Error.ServiceUnknown" {
		return errTrapServiceNotRunning
	}
	return err
}

// GetTrapStatus returns what the trap is doing, as the JSON the trap reports: State, and
// depending on the state Enabled, DisabledReason, Request, CagePhase and CameraEnabled
// (see status_reply in spool-py).
func (api *ManagementAPI) GetTrapStatus(w http.ResponseWriter, r *http.Request) {
	var status string
	if !storeTrapCall(&w, "Status", []any{&status}) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, status)
}

// RestartTrap restarts the trap that is connected to the device.
// This is also how the trap is taken out of manual mode.
func (api *ManagementAPI) RestartTrap(w http.ResponseWriter, r *http.Request) {
	log.Println("restarting trap")
	callTrap(&w, "Restart")
}

// StopTrap stops whatever the trap is doing, interrupting a spool or door that is part
// way through moving. This puts the trap into manual mode, so it stays stopped until it
// is restarted.
func (api *ManagementAPI) StopTrap(w http.ResponseWriter, r *http.Request) {
	log.Println("stopping trap")
	callTrap(&w, "Stop")
}

// ReleaseTrapSpool releases the spool on the trap.
// This puts the trap into manual mode, where it stops running its sequence until restarted.
func (api *ManagementAPI) ReleaseTrapSpool(w http.ResponseWriter, r *http.Request) {
	log.Println("releasing trap spool")
	callTrap(&w, "ReleaseSpool")
}

// ResetTrapSpool resets the spool on the trap.
// This puts the trap into manual mode, where it stops running its sequence until restarted.
func (api *ManagementAPI) ResetTrapSpool(w http.ResponseWriter, r *http.Request) {
	log.Println("resetting trap spool")
	callTrap(&w, "ResetSpool")
}

// trapDoorNumber reads the door number out of the route. The route only matches 1 and 2,
// so this can only fail if that pattern is widened without updating the trap.
func trapDoorNumber(w *http.ResponseWriter, r *http.Request) (int32, bool) {
	door, err := strconv.Atoi(mux.Vars(r)["door"])
	if err != nil || (door != 1 && door != 2) {
		badRequest(w, errors.New("door must be 1 or 2"))
		return 0, false
	}
	return int32(door), true
}

// OpenTrapDoor opens one of the ratchet doors on the trap, ratcheting it up and holding it.
// This puts the trap into manual mode, where it stops running its sequence until restarted.
func (api *ManagementAPI) OpenTrapDoor(w http.ResponseWriter, r *http.Request) {
	door, ok := trapDoorNumber(&w, r)
	if !ok {
		return
	}
	log.Printf("opening trap door %d", door)
	callTrap(&w, "OpenDoor", door)
}

// CloseTrapDoor closes one of the ratchet doors on the trap, releasing it so it drops.
// This puts the trap into manual mode, where it stops running its sequence until restarted.
func (api *ManagementAPI) CloseTrapDoor(w http.ResponseWriter, r *http.Request) {
	door, ok := trapDoorNumber(&w, r)
	if !ok {
		return
	}
	log.Printf("closing trap door %d", door)
	callTrap(&w, "CloseDoor", door)
}

// cageCommandMethods maps the command in a /trap/cage/{command} route to the trap DBus
// method that sends it.
var cageCommandMethods = map[string]string{
	"hold":    "CageHold",
	"release": "CageRelease",
	"kill":    "CageKill",
	"wait":    "CageWait",
	"escaped": "CageEscaped",
	"killed":  "CageKilled",
}

// CageCommand sends a command for the animal held in the cage on a trap that has one.
// hold, release and kill are for while the animal is shut in the cage, and wait, escaped
// and killed are for once it has been released or let through to the kill mechanism.
// Unlike the other trap requests these don't put the trap into manual mode. The trap
// refuses a command that doesn't apply at the time, and the reason is returned.
func (api *ManagementAPI) CageCommand(w http.ResponseWriter, r *http.Request) {
	command := mux.Vars(r)["command"]
	method, ok := cageCommandMethods[command]
	if !ok {
		badRequest(&w, fmt.Errorf("unknown cage command %q", command))
		return
	}
	log.Printf("sending cage command %s", command)
	callTrap(&w, method)
}

// CheckSaltConnection will try to ping the salt server and return the response
func (api *ManagementAPI) CheckSaltConnection(w http.ResponseWriter, r *http.Request) {
	log.Println("pinging salt server")
	state, err := saltrequester.RunPingSync()
	if err != nil {
		log.Printf("error running salt sync ping: %v", err)
		serverError(&w, errors.New("failed to make ping call to salt server"))
		return
	}
	json.NewEncoder(w).Encode(state)
}

// StartSaltUpdate will start a salt update process if not already running
func (api *ManagementAPI) StartSaltUpdate(w http.ResponseWriter, r *http.Request) {
	var requestBody struct {
		Force bool `json:"force"`
	}

	// Decode the JSON request body if there is one.
	if r.ContentLength >= 0 {
		if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
			serverError(&w, errors.New("failed to parse request body"))
			return
		}
	}

	state, err := saltrequester.State()
	if err != nil {
		serverError(&w, errors.New("failed to check salt state"))
		return
	}

	// Check if the update is already running
	if state.RunningUpdate {
		w.Write([]byte("already running salt update"))
		return
	}

	// Check if we should force the update
	if requestBody.Force {
		err := saltrequester.ForceUpdate()
		if err != nil {
			log.Printf("error forcing salt update: %v", err)
			serverError(&w, errors.New("failed to force salt update"))
			return
		}
		w.Write([]byte("force salt update started"))
		return
	}

	// Run the update, this will only run an update if one is required.
	err = saltrequester.RunUpdate()
	if err != nil {
		log.Printf("error calling a salt update: %v", err)
		serverError(&w, errors.New("failed to call a salt update"))
		return
	}
	w.Write([]byte("salt update started"))
}

// GetSaltUpdateState will get the salt update status
func (api *ManagementAPI) GetSaltUpdateState(w http.ResponseWriter, r *http.Request) {
	state, err := saltrequester.State()
	if err != nil {
		log.Printf("error getting salt state: %v", err)
		serverError(&w, errors.New("failed to get salt state"))
		return
	}
	json.NewEncoder(w).Encode(state)
}

// GetSaltAutoUpdate will check if salt auto update is enabled
func (api *ManagementAPI) GetSaltAutoUpdate(w http.ResponseWriter, r *http.Request) {
	autoUpdate, err := saltrequester.IsAutoUpdateOn()
	if err != nil {
		log.Printf("error getting salt auto update state: %v", err)
		serverError(&w, errors.New("failed to get salt auto update state"))
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"autoUpdate": autoUpdate})
}

// PostSaltAutoUpdate will set if auto update is enabled or not
func (api *ManagementAPI) PostSaltAutoUpdate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		parseFormErrorResponse(&w, err)
		return
	}
	autoUpdateStr := strings.ToLower(r.Form.Get("autoUpdate"))
	if autoUpdateStr != "true" && autoUpdateStr != "false" {
		parseFormErrorResponse(&w, errors.New("invalid value for autoUpdate"))
		return
	}
	autoUpdate := strings.ToLower(autoUpdateStr) == "true"
	if err := saltrequester.SetAutoUpdate(autoUpdate); err != nil {
		log.Printf("error setting auto update: %v", err)
		serverError(&w, errors.New("failed to set auto update"))
	}
}

func (api *ManagementAPI) GetServiceLogs(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		parseFormErrorResponse(&w, err)
		return
	}
	service := r.Form.Get("service")
	if service == "" {
		parseFormErrorResponse(&w, errors.New("service field was empty"))
		return
	}
	lines, err := parseIntFromForm("lines", r.Form)
	if err != nil {
		parseFormErrorResponse(&w, err)
		return
	}
	logs, err := getServiceLogs(service, lines)
	if err != nil {
		serverError(&w, err)
		return
	}
	json.NewEncoder(w).Encode(logs)
}

func (api *ManagementAPI) GetServiceStatus(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		parseFormErrorResponse(&w, err)
		return
	}
	service := r.Form.Get("service")
	if service == "" {
		parseFormErrorResponse(&w, errors.New("service field was empty"))
		return
	}
	serviceStatus, err := getServiceStatusAndDuration(service)
	if err != nil {
		serverError(&w, err)
		return
	}
	json.NewEncoder(w).Encode(serviceStatus)
}

type BatteryReading struct {
	Time                string `json:"time"`
	MainBattery         string `json:"mainBattery"`
	MainBatteryLow      string `json:"mainBatteryLow"`
	RTCBattery          string `json:"rtcBattery"`
	BatteryType         string `json:"batteryType"`
	BatteryChemistry    string `json:"batteryChemistry"`
	BatteryCellCount    string `json:"batteryCellCount"`
	BatteryPercentage   string `json:"batteryPercentage"`
	VoltageSource       string `json:"voltageSource"`
	ErrorStatus         string `json:"errorStatus"`
	DischargeRate       string `json:"dischargeRate"`
	HoursRemaining      string `json:"hoursRemaining"`
	DepletionConfidence string `json:"depletionConfidence"`
}

func getLastBatteryReading() (BatteryReading, error) {
	file, err := os.Open("/var/log/battery-readings.csv")
	if err != nil {
		return BatteryReading{}, err
	}
	defer file.Close()

	var lastLine string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		lastLine = scanner.Text()
	}

	if scanner.Err() != nil {
		return BatteryReading{}, scanner.Err()
	}

	parts := strings.Split(lastLine, ",")
	if len(parts) < 4 {
		return BatteryReading{}, errors.New("unexpected format in battery-readings.csv")
	}

	reading := BatteryReading{
		Time:           strings.TrimSpace(parts[0]),
		MainBattery:    strings.TrimSpace(parts[1]),
		MainBatteryLow: strings.TrimSpace(parts[2]),
		RTCBattery:     strings.TrimSpace(parts[3]),
	}

	// CSV format: timestamp, HV, LV, RTC, chemistry, cells, percent, rail, error, discharge_rate, hours_remaining, confidence
	if len(parts) >= 5 {
		reading.BatteryChemistry = strings.TrimSpace(parts[4])
	}
	if len(parts) >= 6 {
		reading.BatteryCellCount = strings.TrimSpace(parts[5])
	}
	if len(parts) >= 7 {
		reading.BatteryPercentage = strings.TrimSpace(parts[6])
	}
	if len(parts) >= 8 {
		reading.VoltageSource = strings.TrimSpace(parts[7])
	}
	if len(parts) >= 9 {
		reading.ErrorStatus = strings.TrimSpace(parts[8])
	}
	if len(parts) >= 10 {
		reading.DischargeRate = strings.TrimSpace(parts[9])
	}
	if len(parts) >= 11 {
		reading.HoursRemaining = strings.TrimSpace(parts[10])
	}
	if len(parts) >= 12 {
		reading.DepletionConfidence = strings.TrimSpace(parts[11])
	}

	return reading, nil
}

func (api *ManagementAPI) GetTestVideos(w http.ResponseWriter, r *http.Request) {
	recordingNames := []string{}
	testRecordingsPath := "/var/spool/cptv/test-recordings"
	_, err := os.Stat(testRecordingsPath)
	if os.IsNotExist(err) {
		http.Error(w, "Directory does not exist", http.StatusNotFound)
		json.NewEncoder(w).Encode(recordingNames)
		return
	}
	recordings, err := os.ReadDir(testRecordingsPath)
	if err != nil {
		serverError(&w, err)
		return
	}

	for _, recording := range recordings {
		if strings.HasSuffix(recording.Name(), ".cptv") {
			recordingNames = append(recordingNames, recording.Name())
		}
	}
	json.NewEncoder(w).Encode(recordingNames)
}

type VideoRequest struct {
	Video string `json:"video"`
}

func (api *ManagementAPI) UploadTestRecording(w http.ResponseWriter, r *http.Request) {
	log.Info("Uploading test recording")
	if err := r.ParseMultipartForm(100 << 20); err != nil {
		parseFormErrorResponse(&w, err)
		return
	}
	file, handler, err := r.FormFile("recording")
	if err != nil {
		serverError(&w, err)
		return
	}
	defer file.Close()

	fileBytes, err := io.ReadAll(file)
	if err != nil {
		serverError(&w, err)
		return
	}

	err = os.MkdirAll("/var/spool/cptv/test-recordings", 0755)
	if err != nil {
		serverError(&w, err)
		return
	}

	err = os.WriteFile("/var/spool/cptv/test-recordings/"+handler.Filename, fileBytes, 0644)
	if err != nil {
		serverError(&w, err)
		return
	}
}
func (api *ManagementAPI) IsPlaying(w http.ResponseWriter, r *http.Request) {
	conn, err := dbus.SystemBus()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	recorder := conn.Object("org.cacophony.thermalrecorder", "/org/cacophony/thermalrecorder")
	file := ""
	err = recorder.Call("org.cacophony.thermalrecorder.ParsingFile", 0).Store(&file)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"parsing": file})
}

func (api *ManagementAPI) ClassifierIsReady(w http.ResponseWriter, r *http.Request) {
	conn, err := dbus.SystemBus()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	recorder := conn.Object("org.cacophony.thermalrecorder", "/org/cacophony/thermalrecorder")
	ready := false
	err = recorder.Call("org.cacophony.thermalrecorder.IsReady", 0).Store(&ready)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(map[string]bool{"ready": ready, "dbusReady": true})
}

func (api *ManagementAPI) PlayTestVideo(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		parseFormErrorResponse(&w, err)
		return
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusInternalServerError)
		return
	}

	var req VideoRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		log.Printf("Failed to parse request body: %s, error: %s", bodyBytes, err)
		http.Error(w, "Failed to parse request body", http.StatusBadRequest)
		return
	}

	var recorderConfig goconfig.ThermalRecorder
	if err := api.config.Unmarshal(goconfig.ThermalRecorderKey, &recorderConfig); err != nil {
		serverError(&w, err)
		return
	}

	status := getServiceStatus("thermal-recorder-py")
	if !status.Active && recorderConfig.UseLowPowerMode {
		manageService("start", "thermal-recorder-py")
		json.NewEncoder(w).Encode(map[string]bool{"success": true, "serviceStarting": true})
		return
	}
	err = runPlayCommand(req, 0)
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "dbusStarting": true})
		return
	}
	json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func runPlayCommand(req VideoRequest, timeoutSeconds int) error {
	videoName := "/var/spool/cptv/test-recordings/" + req.Video
	log.Printf("Playing %s", videoName)

	conn, err := dbus.SystemBus()
	if err != nil {
		return err
	}

	recorder := conn.Object("org.cacophony.thermalrecorder", "/org/cacophony/thermalrecorder")

	deadline := time.Now().Add(time.Duration(timeoutSeconds) * time.Second)
	for {
		err = recorder.Call("org.cacophony.thermalrecorder.ParseFile", 0, videoName, 9, -1).Err
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			log.Printf("Failed to play run command timed out after %v to connect to thermalrecorder dbus", timeoutSeconds)
			return err
		}
		time.Sleep(time.Second)
	}
}

// Start or stop a service
func manageService(action, serviceName string) error {
	cmd := exec.Command("systemctl", action, serviceName)
	err := cmd.Run()
	if err != nil {
		return fmt.Errorf("failed to %s service %s: %v", action, serviceName, err)
	}
	log.Printf("Service %s %sd successfully.\n", serviceName, action)
	return nil
}

// Network API
func (api *ManagementAPI) GetNetworkInterfaces(w http.ResponseWriter, r *http.Request) {
	interfaces, err := net.Interfaces()
	if err != nil {
		log.Printf("Error getting network interfaces: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "failed to get network interfaces\n")
		return
	}

	var result []map[string]interface{}
	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			log.Printf("Error getting addresses for interface %s: %v", iface.Name, err)
			continue // Skip this interface
		}

		var addrStrings []string
		for _, addr := range addrs {
			addrStrings = append(addrStrings, addr.String())
		}

		result = append(result, map[string]interface{}{
			"name":       iface.Name,
			"addresses":  addrStrings,
			"mtu":        iface.MTU,
			"macAddress": iface.HardwareAddr.String(),
			"flags":      iface.Flags.String(),
		})
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(result)
}

var errNoWifiInterface = errors.New("no active wifi interface found")

// getActiveWifiInterface returns the first Wi-Fi interface that appears to be active.
func getActiveWifiInterface() (string, error) {
	if iface, err := getActiveWifiInterfaceNMCLI(); err == nil {
		log.Printf("Detected Wi-Fi interface via nmcli: %s", iface)
		return iface, nil
	} else {
		log.Printf("nmcli detection failed: %v", err)
	}
	iface, err := getActiveWifiInterfaceFromNet()
	if err == nil {
		log.Printf("Detected Wi-Fi interface via net fallback: %s", iface)
	}
	return iface, err
}

func getActiveWifiInterfaceNMCLI() (string, error) {
	cmd := exec.Command("nmcli", "-t", "-f", "DEVICE,TYPE,STATE", "device", "status")
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}

	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	for _, line := range lines {
		log.Printf("nmcli status line: %s", line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 3 {
			continue
		}
		device, devType, state := parts[0], parts[1], parts[2]
		if devType == "wifi" && strings.HasPrefix(state, "connected") {
			return device, nil
		}
	}

	return "", errNoWifiInterface
}

func getActiveWifiInterfaceFromNet() (string, error) {
	log.Println("Falling back to net.Interfaces() for Wi-Fi detection")
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}

	var wifiIfaces []net.Interface
	for _, iface := range interfaces {
		if strings.HasPrefix(iface.Name, "wl") {
			wifiIfaces = append(wifiIfaces, iface)
		}
	}

	for _, iface := range wifiIfaces {
		if interfaceHasUsableIP(iface) {
			return iface.Name, nil
		}
	}

	for _, iface := range wifiIfaces {
		if interfaceIsOperational(iface.Name) {
			return iface.Name, nil
		}
	}

	if len(wifiIfaces) > 0 {
		return wifiIfaces[0].Name, nil
	}

	return "", errNoWifiInterface
}

func interfaceIsOperational(name string) bool {
	log.Printf("Checking operstate for interface %s", name)
	stateBytes, err := os.ReadFile(filepath.Join("/sys/class/net", name, "operstate"))
	if err != nil {
		iface, ifaceErr := net.InterfaceByName(name)
		if ifaceErr != nil {
			log.Printf("operstate read failed for %s: %v, also failed to read interface flags: %v", name, err, ifaceErr)
			return false
		}
		log.Printf("operstate read failed for %s: %v; flags: %s", name, err, iface.Flags.String())
		return iface.Flags&net.FlagUp != 0
	}
	state := strings.TrimSpace(string(stateBytes))
	log.Printf("operstate for %s is %s", name, state)
	return state == "up" || state == "unknown"
}

func interfaceHasUsableIP(iface net.Interface) bool {
	if !interfaceIsOperational(iface.Name) {
		return false
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		addrParts := strings.SplitN(addr.String(), "/", 2)
		ip := net.ParseIP(addrParts[0])
		if ip == nil {
			continue
		}
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			continue
		}
		return true
	}
	return false
}

func getCurrentWifiNetwork() (string, error) {
	iface, err := getActiveWifiInterface()
	if err != nil {
		if errors.Is(err, errNoWifiInterface) {
			return "", nil
		}
		return "", err
	}

	cmd := exec.Command("iwgetid", iface, "-r")
	output, err := cmd.Output()
	if err != nil {
		if len(output) == 0 {
			return "", nil
		}
		log.Printf("iwgetid failed on %s: %v", iface, err)
		return "", err
	}

	return strings.TrimSpace(string(output)), nil
}

// CheckInternetConnection checks if a specified network interface has internet access
func CheckInternetConnection(interfaceName string) bool {
	iface, err := net.InterfaceByName(interfaceName)
	if err != nil {
		return false
	}
	args := []string{"-I", iface.Name, "-c", "3", "-n", "-W", "15", "1.1.1.1"}

	if err := exec.Command("ping", args...).Run(); err != nil {
		log.Printf("ping via %s failed: %v", iface.Name, err)
		return false
	}
	return true
}

func (api *ManagementAPI) CheckModemInternetConnection(w http.ResponseWriter, r *http.Request) {
	// Check if connected to modem
	log.Println("Checking modem connection")
	connected := CheckInternetConnection("usb0")
	log.Printf("Modem connection: %v", connected)

	// Send the current network as a JSON response
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]bool{"connected": connected})
}

// Check Wifi Connection
func (api *ManagementAPI) CheckWifiInternetConnection(w http.ResponseWriter, r *http.Request) {
	// Check if connected to Wi-Fi
	log.Println("Checking Wi-Fi connection")
	iface, err := getActiveWifiInterface()
	if err != nil {
		if !errors.Is(err, errNoWifiInterface) {
			log.Printf("Error determining active Wi-Fi interface: %v", err)
		} else {
			log.Println("No active Wi-Fi interface detected")
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]bool{"connected": false})
		return
	}
	log.Printf("Using Wi-Fi interface: %s", iface)
	connected := CheckInternetConnection(iface)
	log.Printf("Wi-Fi connection: %v", connected)

	// Send the current network as a JSON response
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]bool{"connected": connected})
}

func (api *ManagementAPI) GetCurrentWifiNetwork(w http.ResponseWriter, r *http.Request) {
	// Get the current Wi-Fi network
	log.Println("Getting current Wi-Fi network")
	currentNetwork, err := getCurrentWifiNetwork()
	if err != nil {
		log.Printf("Error getting current Wi-Fi network: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "failed to get current Wi-Fi network\n")
		return
	}
	log.Printf("Current Wi-Fi network: %s", currentNetwork)

	// Send the current network as a JSON response
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{"SSID": currentNetwork})
}

func (api *ManagementAPI) ConnectToWifi(w http.ResponseWriter, r *http.Request) {
	var wifiDetails struct {
		SSID     string `json:"ssid"`
		Password string `json:"password"`
	}

	// Decode the JSON body
	if err := json.NewDecoder(r.Body).Decode(&wifiDetails); err != nil {
		log.Printf("Error decoding request: %v", err)
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	// Get currently saved Wi-Fi networks
	_, saved := netmanagerclient.FindNetworkBySSID(wifiDetails.SSID)

	// Find network in saved networks array
	if !saved {
		log.Printf("Attempting to connect to Wi-Fi SSID: %s", wifiDetails.SSID)
		if err := netmanagerclient.AddWifiNetwork(wifiDetails.SSID, wifiDetails.Password); err != nil {
			log.Printf("Error connecting to Wi-Fi: %v", err)
			http.Error(w, "Failed to connect to Wi-Fi: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if err := netmanagerclient.EnableWifi(true); err != nil {
			log.Printf("Error enabling Wi-Fi: %v", err)
			http.Error(w, "Failed to enable Wi-Fi: "+err.Error(), http.StatusInternalServerError)
			return
		}

		log.Println("Connected to Wi-Fi successfully")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Connected to Wi-Fi successfully"))
	} else {
		if err := netmanagerclient.ConnectWifiNetwork(wifiDetails.SSID); err != nil {
			log.Printf("Error connecting to Wi-Fi: %v", err)
			http.Error(w, "Failed to connect to Wi-Fi: "+err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("Wi-Fi network already saved: %s", wifiDetails.SSID)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Wi-Fi network already saved"))
	}
}

func (api *ManagementAPI) DisconnectFromWifi(w http.ResponseWriter, r *http.Request) {
	currentSSID, err := getCurrentWifiNetwork()
	if err != nil {
		log.Printf("Error getting current Wi-Fi network: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "failed to get current Wi-Fi network\n")
		return
	}
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, "disconnecting from Wi-Fi network\n")
	go func() {
		if err := netmanagerclient.DisconnectWifiNetwork(currentSSID, true); err != nil {
			log.Printf("Error removing Wi-Fi network: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, "failed to remove Wi-Fi network\n")
			return
		}
	}()
}

func (api *ManagementAPI) ForgetWifiNetwork(w http.ResponseWriter, r *http.Request) {
	// Parse request for SSID
	var wifiDetails struct {
		SSID string `json:"ssid"`
	}

	// Decode the JSON body
	if err := json.NewDecoder(r.Body).Decode(&wifiDetails); err != nil {
		log.Printf("Error decoding request: %v", err)
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	log.Printf("Will forget Wi-Fi network: %s", wifiDetails.SSID)
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, "will forget Wi-Fi network shortly\n")
	currentSSID, err := getCurrentWifiNetwork()
	if err != nil {
		log.Printf("Error getting current Wi-Fi network: %v", err)
		currentSSID = ""
	}
	currentlyConnected := currentSSID == wifiDetails.SSID
	go func(ssid string, connected bool) {
		if err := netmanagerclient.RemoveWifiNetwork(ssid, connected, connected); err != nil {
			log.Printf("Error removing Wi-Fi network: %v", err)
			return
		}
	}(wifiDetails.SSID, currentlyConnected)
}

func streamOutput(pipe io.ReadCloser) {
	scanner := bufio.NewScanner(pipe)
	for scanner.Scan() {
		log.Println(scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		log.Errorf("Error when printing output: %v", err)
	}
}

func (api *ManagementAPI) GetBattery(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		parseFormErrorResponse(&w, err)
		return
	}
	battery, err := getLastBatteryReading()
	if err != nil {
		serverError(&w, err)
		return
	}
	json.NewEncoder(w).Encode(battery)
}

// GetBatteryConfig returns the current battery configuration
func (api *ManagementAPI) GetBatteryConfig(w http.ResponseWriter, r *http.Request) {
	batteryConfig := goconfig.DefaultBattery()
	if err := api.config.Unmarshal(goconfig.BatteryKey, &batteryConfig); err != nil {
		log.Printf("Failed to read battery config: %v", err)
		serverError(&w, err)
		return
	}

	// Get available chemistries
	availableChemistries := goconfig.GetAvailableChemistries()

	response := map[string]interface{}{
		"currentChemistry":     batteryConfig.Chemistry,
		"currentCellCount":     batteryConfig.ManualCellCount,
		"manuallyConfigured":   batteryConfig.IsManuallyConfigured(),
		"availableChemistries": availableChemistries,
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

// SetBatteryConfig sets manual battery chemistry and cell count override
func (api *ManagementAPI) SetBatteryConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Chemistry string `json:"chemistry"`
		CellCount int    `json:"cellCount"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		badRequest(&w, err)
		return
	}

	if req.Chemistry == "" && req.CellCount == 0 {
		badRequest(&w, errors.New("at least one of chemistry or cellCount must be provided"))
		return
	}

	// Load current battery config, starting with defaults
	batteryConfig := goconfig.DefaultBattery()
	if err := api.config.Unmarshal(goconfig.BatteryKey, &batteryConfig); err != nil {
		log.Printf("Failed to read battery config: %v", err)
		serverError(&w, err)
		return
	}

	// Set manual configuration
	if err := batteryConfig.SetManualConfiguration(req.Chemistry, req.CellCount); err != nil {
		badRequest(&w, err)
		return
	}

	// Debug logging
	log.Printf("Battery config before save - ManuallyConfigured: %v, Chemistry: '%s', CellCount: %d",
		batteryConfig.IsManuallyConfigured(), batteryConfig.Chemistry, batteryConfig.ManualCellCount)

	// Save updated config
	if err := api.config.Set(goconfig.BatteryKey, &batteryConfig); err != nil {
		log.Printf("Failed to save battery config: %v", err)
		serverError(&w, err)
		return
	}

	log.Printf("Battery manually configured - Chemistry: %s, CellCount: %d", req.Chemistry, req.CellCount)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":    "success",
		"chemistry": req.Chemistry,
		"cellCount": req.CellCount,
	})
}

// ClearBatteryConfig clears manual battery configuration and returns to auto-detection
func (api *ManagementAPI) ClearBatteryConfig(w http.ResponseWriter, r *http.Request) {
	// Load current battery config, starting with defaults
	batteryConfig := goconfig.DefaultBattery()
	if err := api.config.Unmarshal(goconfig.BatteryKey, &batteryConfig); err != nil {
		log.Printf("Failed to read battery config: %v", err)
		serverError(&w, err)
		return
	}

	// Clear manual configuration
	batteryConfig.ClearManualConfiguration()

	// Save updated config
	if err := api.config.Set(goconfig.BatteryKey, &batteryConfig); err != nil {
		log.Printf("Failed to save battery config: %v", err)
		serverError(&w, err)
		return
	}

	log.Printf("Battery configuration cleared, returning to auto-detection")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{"status": "success", "message": "Auto-detection enabled"})
}

func getModemDbus() (dbus.BusObject, error) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return nil, err
	}
	return conn.Object("org.cacophony.modemd", "/org/cacophony/modemd"), nil
}

func (api *ManagementAPI) ModemStayOnFor(w http.ResponseWriter, r *http.Request) {
	modemDbus, err := getModemDbus()
	if err != nil {
		log.Println(err)
		http.Error(w, "Failed to connect to DBus", http.StatusInternalServerError)
		return
	}

	minutes, err := strconv.Atoi(r.FormValue("minutes"))
	if err != nil {
		badRequest(&w, err)
		return
	}
	err = modemDbus.Call("org.cacophony.modemd.StayOnFor", 0, minutes).Store()
	if err != nil {
		log.Println(err)
		http.Error(w, "Failed to request modem to stay on", http.StatusInternalServerError)
		return
	}
}

func (api *ManagementAPI) GetModem(w http.ResponseWriter, r *http.Request) {
	// Send dbus call to modem service to get all modem statuses
	modemDbus, err := getModemDbus()
	if err != nil {
		log.Println(err)
		http.Error(w, "Failed to connect to DBus", http.StatusInternalServerError)
		return
	}

	var status map[string]interface{}
	err = modemDbus.Call("org.cacophony.modemd.GetStatus", 0).Store(&status)
	if err != nil {
		log.Println(err)
		http.Error(w, "Failed to get modem status", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	if err := encoder.Encode(status); err != nil {
		http.Error(w, "Failed to encode status to JSON", http.StatusInternalServerError)
	}
}

func (api *ManagementAPI) GetSaltGrains(w http.ResponseWriter, r *http.Request) {
	file, err := os.Open("/etc/salt/grains")
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to open grains file: %v", err), http.StatusInternalServerError)
		return
	}
	defer file.Close()

	grains := make(map[string]interface{})
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 {
			key := strings.TrimSpace(parts[0])
			value := strings.TrimSpace(parts[1])
			grains[key] = value
		}
	}
	if err := scanner.Err(); err != nil {
		http.Error(w, fmt.Sprintf("Failed to parse grains file: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	if err := encoder.Encode(grains); err != nil {
		http.Error(w, "Failed to encode grains to JSON", http.StatusInternalServerError)
	}
}

// SetSaltGrains handles the HTTP request to set the grains from a JSON payload
func (api *ManagementAPI) SetSaltGrains(w http.ResponseWriter, r *http.Request) {
	// Read body as a JSON
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	// Parse JSON body
	var grains map[string]string
	if err := json.Unmarshal(body, &grains); err != nil {
		http.Error(w, "Failed to parse JSON body", http.StatusBadRequest)
		return
	}

	// Validate and set grains
	approvedKeyAndValues := map[string][]string{
		"environment": {"tc2-dev", "tc2-test", "tc2-prod"},
	}
	for key, value := range grains {
		if approvedValues, ok := approvedKeyAndValues[key]; !ok {
			http.Error(w, fmt.Sprintf("Key %s is not approved for setting grains", key), http.StatusBadRequest)
			return
		} else {
			approved := false
			for _, approvedValue := range approvedValues {
				if value == approvedValue {
					approved = true
					break
				}
			}
			if !approved {
				http.Error(w, fmt.Sprintf("Value %s is not approved for key %s", value, key), http.StatusBadRequest)
				return
			}
		}

		if !saltutil.IsSaltIdSet() {
			http.Error(w, "Salt is not yet ready to set grains", http.StatusInternalServerError)
			return
		}
		// Run locally so if there is no internet connection it can still be updated.
		cmd := exec.Command("salt-call", "--local", "grains.setval", key, value)
		if output, err := cmd.CombinedOutput(); err != nil {
			http.Error(w, fmt.Sprintf("failed to set grain: %s, output: %s", err, output), http.StatusInternalServerError)
			return
		}
	}
}

func (api *ManagementAPI) SetAPN(w http.ResponseWriter, r *http.Request) {
	var apnDetails struct {
		APN string `json:"apn"`
	}
	if err := json.NewDecoder(r.Body).Decode(&apnDetails); err != nil {
		log.Printf("Error decoding request: %v", err)
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	log.Printf("Received APN to set: %s", apnDetails.APN)

	// Set APN using modemd dbus service
	modemDbus, err := getModemDbus()
	if err != nil {
		log.Println(err)
		http.Error(w, "Failed to connect to DBus", http.StatusInternalServerError)
		return
	}
	err = modemDbus.Call("org.cacophony.modemd.SetAPN", 0, apnDetails.APN).Store()
	if err != nil {
		log.Println(err)
		http.Error(w, "Failed to set APN", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

func getDeviceType() string {
	data, err := os.ReadFile("/etc/salt/minion_id")
	if err != nil {
		log.Println(err)
		return ""
	}

	parts := strings.Split(string(data), "-")
	if len(parts) < 2 {
		log.Printf("Failed to parse '%s' device type from /etc/salt/minion_id", string(data))
		return ""
	}

	return strings.Join(parts[:len(parts)-1], "-")
}

func (api *ManagementAPI) RestartService(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		parseFormErrorResponse(&w, err)
		return
	}
	service := r.Form.Get("service")
	if service == "" {
		parseFormErrorResponse(&w, errors.New("service field was empty"))
		return
	}
	_, err := exec.Command("systemctl", "restart", service).Output()
	if err != nil {
		serverError(&w, err)
		return
	}
}

type serviceStatus struct {
	Enabled  bool
	Active   bool
	Duration int
}

func getServiceStatus(service string) *serviceStatus {
	status := &serviceStatus{}
	enabledOut, _ := exec.Command("systemctl", "is-enabled", service).Output()
	status.Enabled = strings.TrimSpace(string(enabledOut)) == "enabled"
	activeOut, _ := exec.Command("systemctl", "is-active", service).Output()
	status.Active = strings.TrimSpace(string(activeOut)) == "active"
	return status
}

func getServiceStatusAndDuration(service string) (*serviceStatus, error) {
	status := getServiceStatus(service)
	enabledOut, _ := exec.Command("systemctl", "is-enabled", service).Output()
	status.Enabled = strings.TrimSpace(string(enabledOut)) == "enabled"
	activeOut, _ := exec.Command("systemctl", "is-active", service).Output()
	status.Active = strings.TrimSpace(string(activeOut)) == "active"
	if !status.Active {
		return status, nil
	}

	pidofOut, err := exec.Command("pidof", service).Output()
	if err != nil {
		return nil, err
	}
	pidOfStr := strings.TrimSpace(string(pidofOut))
	_, err = strconv.Atoi(pidOfStr)
	if err != nil {
		return nil, err
	}
	eTimeOut, err := exec.Command("ps", "-p", pidOfStr, "-o", "etimes").Output()
	if err != nil {
		return nil, err
	}
	eTimeStr := strings.TrimSpace(string(eTimeOut))
	eTimeStr = strings.TrimPrefix(eTimeStr, "ELAPSED")
	eTimeStr = strings.TrimSpace(eTimeStr)
	eTime, err := strconv.Atoi(eTimeStr)
	if err != nil {
		return nil, err
	}
	status.Duration = eTime
	return status, nil
}

func getListOfEvents(r *http.Request) ([]uint64, error) {
	r.ParseForm()
	keysStr := r.Form.Get("keys")
	var keys []uint64
	if err := json.Unmarshal([]byte(keysStr), &keys); err != nil {
		return nil, fmt.Errorf("failed to parse keys '%s' as a list of uint64: %v", keysStr, err)
	}
	return keys, nil
}

func parseIntFromForm(field string, form url.Values) (int, error) {
	intStr := form.Get(field)
	if intStr == "" {
		return 0, fmt.Errorf("didn't find a value for '%s'", field)
	}
	i, err := strconv.Atoi(intStr)
	if err != nil {
		return 0, fmt.Errorf("failed to parse '%s' from field '%s' to an int: %v", intStr, field, err)
	}
	return i, nil
}

func parseFormErrorResponse(w *http.ResponseWriter, err error) {
	(*w).WriteHeader(http.StatusBadRequest)
	io.WriteString((*w), fmt.Sprintf("failed to parse form: %v", err))
}

func getServiceLogs(service string, lines int) ([]string, error) {
	out, err := exec.Command(
		"/bin/journalctl",
		"-u", service,
		"--no-pager",
		"-n", fmt.Sprint(lines)).Output()
	if err != nil {
		return nil, err
	}
	logLines := strings.Split(string(out), "\n")
	if logLines[len(logLines)-1] == "" { // sometimes the last line is an empty string
		return logLines[:len(logLines)-1], nil
	}
	return logLines, nil
}

func (api *ManagementAPI) GetWifiNetworks(w http.ResponseWriter, r *http.Request) {
	networks, err := netmanagerclient.ListUserSavedWifiNetworks()
	if err != nil {
		serverError(&w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(networks)
}

func (api *ManagementAPI) PostWifiNetwork(w http.ResponseWriter, r *http.Request) {
	ssid := r.FormValue("ssid")
	if ssid == "" {
		badRequest(&w, errors.New("ssid field was empty"))
		return
	}
	psk := r.FormValue("psk")
	if psk == "" {
		badRequest(&w, errors.New("psk field was empty"))
		return
	}
	if err := netmanagerclient.AddWifiNetwork(ssid, psk); err != nil {
		if _, ok := err.(netmanagerclient.InputError); ok {
			badRequest(&w, err)
			return
		}
		serverError(&w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (api *ManagementAPI) DeleteWifiNetwork(w http.ResponseWriter, r *http.Request) {
	ssid := r.FormValue("ssid")
	if ssid == "" {
		badRequest(&w, errors.New("ssid field was empty"))
		return
	}
	if err := netmanagerclient.RemoveWifiNetwork(ssid, false, false); err != nil {
		if _, ok := err.(netmanagerclient.InputError); ok {
			badRequest(&w, err)
			return
		}
		serverError(&w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (api *ManagementAPI) ScanWifiNetwork(w http.ResponseWriter, r *http.Request) {
	networks, err := netmanagerclient.ScanWiFiNetworks()
	if err != nil {
		serverError(&w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(networks)
}

func (api *ManagementAPI) EnableWifi(w http.ResponseWriter, r *http.Request) {
	if err := netmanagerclient.EnableWifi(false); err != nil {
		serverError(&w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (api *ManagementAPI) EnableHotspot(w http.ResponseWriter, r *http.Request) {
	go func() {
		// TODO Wait before enabling hotspot to give time for response
		time.Sleep(time.Second)
		if err := netmanagerclient.EnableHotspot(true); err != nil {
			log.Println(err)
		}
	}()
	w.WriteHeader(http.StatusOK)
}

func (api *ManagementAPI) GetHotspotInterface(w http.ResponseWriter, r *http.Request) {
	available, err := netmanagerclient.GetHotspotInterfaces()
	if err != nil {
		if errors.Is(err, netmanagerclient.ErrHotspotInterfaceUnsupported) {
			w.WriteHeader(http.StatusNotImplemented)
			io.WriteString(w, "hotspot interface selection not supported by current net manager\n")
			return
		}
		serverError(&w, err)
		return
	}
	selected, err := netmanagerclient.GetHotspotInterface()
	if err != nil {
		if errors.Is(err, netmanagerclient.ErrHotspotInterfaceUnsupported) {
			w.WriteHeader(http.StatusNotImplemented)
			io.WriteString(w, "hotspot interface selection not supported by current net manager\n")
			return
		}
		serverError(&w, err)
		return
	}
	resp := map[string]interface{}{
		"available": available,
		"selected":  selected,
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(resp)
}

func (api *ManagementAPI) SetHotspotInterface(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Interface string `json:"interface"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		badRequest(&w, fmt.Errorf("failed to decode request body: %w", err))
		return
	}

	target := strings.TrimSpace(payload.Interface)
	if strings.EqualFold(target, "auto") {
		target = ""
	}

	if err := netmanagerclient.SetHotspotInterface(target); err != nil {
		var dbusErr *dbus.Error
		switch {
		case errors.Is(err, netmanagerclient.ErrHotspotInterfaceUnsupported):
			w.WriteHeader(http.StatusNotImplemented)
			io.WriteString(w, "hotspot interface selection not supported by current net manager\n")
			return
		case errors.As(err, &dbusErr):
			msg := err.Error()
			if len(dbusErr.Body) > 0 {
				if bodyMsg, ok := dbusErr.Body[0].(string); ok && bodyMsg != "" {
					msg = bodyMsg
				}
			}
			badRequest(&w, errors.New(msg))
			return
		}
		serverError(&w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (api *ManagementAPI) GetConnectionStatus(w http.ResponseWriter, r *http.Request) {
	state, err := netmanagerclient.ReadState()
	if err != nil {
		serverError(&w, err)
		return
	}

	data := map[string]interface{}{
		"state": state,
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(data)
}

func (api *ManagementAPI) SaveWifiNetwork(w http.ResponseWriter, r *http.Request) {
	var wifiDetails struct {
		SSID     string `json:"ssid"`
		Password string `json:"password"`
	}

	// Decode the JSON body
	if err := json.NewDecoder(r.Body).Decode(&wifiDetails); err != nil {
		log.Printf("Error decoding request: %v", err)
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Get currently saved Wi-Fi networks
	_, saved := netmanagerclient.FindNetworkBySSID(wifiDetails.SSID)

	if !saved {
		log.Printf("Attempting to connect to Wi-Fi SSID: %s", wifiDetails.SSID)
		if err := netmanagerclient.AddWifiNetwork(wifiDetails.SSID, wifiDetails.Password); err != nil {
			log.Printf("Error connecting to Wi-Fi: %v", err)
			http.Error(w, "Failed to connect to Wi-Fi: "+err.Error(), http.StatusInternalServerError)
			return
		}
		scanWifis, err := netmanagerclient.ScanWiFiNetworks()
		if err != nil {
			log.Printf("Error scanning Wi-Fi networks: %v", err)
			http.Error(w, "Failed to scan Wi-Fi networks: "+err.Error(), http.StatusInternalServerError)
			return
		}

		var found bool
		for _, wifi := range scanWifis {
			if wifi.SSID == wifiDetails.SSID {
				found = true
				break
			}
		}

		if found {
			if err := netmanagerclient.ConnectWifiNetwork(wifiDetails.SSID); err != nil {
				log.Printf("Error connecting to Wi-Fi: %v", err)
				http.Error(w, "Failed to connect to Wi-Fi: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}

		log.Println("Added Wi-Fi successfully")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Connected to Wi-Fi successfully"))
	} else {
		if err := netmanagerclient.ConnectWifiNetwork(wifiDetails.SSID); err != nil {
			log.Printf("Error connecting to Wi-Fi: %v", err)
			http.Error(w, "Failed to connect to Wi-Fi: "+err.Error(), http.StatusInternalServerError)
			return
		}

		log.Printf("Wi-Fi network already saved: %s", wifiDetails.SSID)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Wi-Fi network already saved"))
	}
}

func (api *ManagementAPI) GetSavedWifiNetworks(w http.ResponseWriter, r *http.Request) {
	networks, err := netmanagerclient.ListUserSavedWifiNetworks()
	if err != nil {
		serverError(&w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(networks)
}

// DownloadAudioFile downloads an audio file
func (api *ManagementAPI) DownloadAudioFile(w http.ResponseWriter, r *http.Request) {
	// Get the file name from the request
	fileName := mux.Vars(r)["fileName"]
	if fileName == "" {
		http.Error(w, "Failed to get file name from request", http.StatusBadRequest)
		return
	}

	// Construct the full path to the aac file
	audioFolderPath := api.recordingDir
	aacFilePath := filepath.Join(audioFolderPath, fileName)
	defer os.Remove(aacFilePath) // Clean up the temporary file when done

	// Open the converted M4A file
	aacFile, err := os.Open(aacFilePath)
	if err != nil {
		log.Printf("Error opening converted M4A file: %v", err)
		http.Error(w, "Failed to open converted audio file", http.StatusInternalServerError)
		return
	}
	defer aacFile.Close()

	// Set the response headers
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", fileName))
	w.Header().Set("Content-Type", "audio/mp4")

	// Send the file as a response
	if _, err := io.Copy(w, aacFile); err != nil {
		log.Printf("Error sending M4A file: %v", err)
		http.Error(w, "Failed to send audio file", http.StatusInternalServerError)
		return
	}
}

func (api *ManagementAPI) GetAudioRecordings(w http.ResponseWriter, r *http.Request) {
	log.Println("get audio recordings")
	names := getAacNames(api.recordingDir)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(names)
}

func (api *ManagementAPI) UploadLogs(w http.ResponseWriter, r *http.Request) {
	twoWeeksAgo := time.Now().AddDate(0, 0, -14).Format("2006-01-02")
	journalctlCmd := exec.Command("journalctl", "--since", twoWeeksAgo)

	logFileName := "/tmp/journalctl-logs-last-2-weeks.log"
	logFile, err := os.Create(logFileName)
	if err != nil {
		log.Printf("Failed to create log file: %v", err)
		serverError(&w, err)
		return
	}
	defer logFile.Close()

	journalctlCmd.Stdout = logFile

	if err := journalctlCmd.Run(); err != nil {
		log.Printf("Failed to run journalctl command: %v", err)
		serverError(&w, err)
		return
	}

	if err := exec.Command("gzip", "-f", logFileName).Run(); err != nil {
		log.Printf("Failed to compress log file: %v", err)
		serverError(&w, err)
		return
	}

	if !saltutil.IsSaltIdSet() {
		http.Error(w, "Salt is not yet ready to upload logs", http.StatusInternalServerError)
		return
	}
	if err := exec.Command("salt-call", "cp.push", logFileName+".gz").Run(); err != nil {
		log.Printf("Error pushing log file with salt: %v", err)
		serverError(&w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
}

func (api *ManagementAPI) EraseFlash(w http.ResponseWriter, r *http.Request) {
	if err := manageService("stop", "tc2-agent"); err != nil {
		serverError(&w, err)
		return
	}
	cmd := exec.Command("tc2-hat-rp2040", "--erase-flash")
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	go streamOutput(stdout)
	go streamOutput(stderr)
	if err := cmd.Run(); err != nil {
		serverError(&w, err)
		manageService("start", "tc2-agent")
		return
	}
	if err := manageService("start", "tc2-agent"); err != nil {
		serverError(&w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func GetTC2AgentDbus() (dbus.BusObject, error) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return nil, err
	}
	return conn.Object("org.cacophony.TC2Agent", "/org/cacophony/TC2Agent"), nil
}

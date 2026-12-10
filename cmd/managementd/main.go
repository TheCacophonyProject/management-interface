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

package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus"

	"github.com/gorilla/mux"
	"golang.org/x/net/websocket"

	goconfig "github.com/TheCacophonyProject/go-config"
	"github.com/TheCacophonyProject/go-cptv/cptvframe"
	"github.com/TheCacophonyProject/go-utils/logging"
	"github.com/TheCacophonyProject/lepton3"
	managementinterface "github.com/TheCacophonyProject/management-interface"
	"github.com/TheCacophonyProject/management-interface/api"
	netmanagerclient "github.com/TheCacophonyProject/rpi-net-manager/netmanagerclient"
	"github.com/TheCacophonyProject/thermal-recorder/headers"
	"github.com/alexflint/go-arg"
)

const (
	configDir     = goconfig.DefaultConfigDir
	socketTimeout = 7 * time.Second
	frameSocket   = "/var/spool/managementd"
)

var (
	haveClients = make(chan bool)
	version     = "<not set>"
	sockets     = make(map[int64]*WebsocketRegistration)
	socketsLock sync.RWMutex
	headerInfo  *headers.HeaderInfo
	frameCh     = make(chan *FrameData, 4)
	connected   atomic.Bool
	log         = logging.NewLogger("info")
	stayOnForMu sync.Mutex
	lastStayOn  time.Time
)

func hasActiveClients() bool {
	socketsLock.RLock()
	defer socketsLock.RUnlock()
	return len(sockets) > 0
}

// maybeTriggerStayOnFor will run the stay-on-for command if needed.
// The stay-on-for command will stop tc2-hat-attiny from shutting down the RPi.
// This should be called when there is an API request, as that indicates that a user is using the camera.
// We throttle this to once every minute to avoid unnecessary calls.
// Because of the use of mutex we run this is a goroutine to avoid blocking the main thread.
// keepAwake keeps the hotspot and the camera on for a while, as someone is using the API.
func keepAwake() {
	netmanagerclient.KeepHotspotOnFor(60 * 5)
	maybeTriggerStayOnFor()
}

func maybeTriggerStayOnFor() {
	go func() {
		stayOnForMu.Lock()
		defer stayOnForMu.Unlock()
		if time.Since(lastStayOn) > time.Minute {
			log.Debug("triggering stay-on-for 5 minutes")
			out, err := exec.Command("stay-on-for", "5").CombinedOutput()
			if err != nil {
				log.Errorf("error running stay-on-for: %s, error: %v", string(out), err)
			} else {
				lastStayOn = time.Now()
			}
		}
	}()
}

type Args struct {
	logging.LogArgs
	IdleTimeout time.Duration `arg:"--idle-timeout" default:"10m" help:"when started by socket activation, exit after this long without requests or clients (0 to never exit)"`
}

func (Args) Version() string {
	return version
}

func procArgs() Args {
	args := Args{}
	arg.MustParse(&args)
	return args
}

func GetTC2AgentDbus() (dbus.BusObject, error) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return nil, err
	}
	return conn.Object("org.cacophony.TC2Agent", "/org/cacophony/TC2Agent"), nil
}

// listenForClassifications subscribes to thermal-recorder's Tracking (live, in-progress)
// and TrackingReprocessed (final) D-Bus signals and forwards them as ClassificationEvents
// through frameCh so they get pushed out to connected websocket clients.
func listenForClassifications() {
	conn, err := dbus.SystemBus()
	if err != nil {
		log.Errorf("classifications: failed to connect to system bus: %v", err)
		return
	}

	rule := "type='signal',interface='org.cacophony.thermalrecorder'"
	if call := conn.BusObject().Call("org.freedesktop.DBus.AddMatch", 0, rule); call.Err != nil {
		log.Errorf("classifications: failed to add match rule: %v", call.Err)
		return
	}

	c := make(chan *dbus.Signal, 10)
	conn.Signal(c)

	log.Info("classifications: listening for D-Bus tracking signals")

	for signal := range c {
		var live bool
		switch signal.Name {
		case "org.cacophony.thermalrecorder.Tracking":
			live = true
		case "org.cacophony.thermalrecorder.TrackingReprocessed":
			live = false
		default:
			continue
		}

		if len(signal.Body) != 14 {
			log.Warnf("classifications: unexpected signal body length %d for %s", len(signal.Body), signal.Name)
			continue
		}

		clipId, ok := signal.Body[0].(int32)
		if !ok {
			log.Warnf("classifications: unexpected ClipId type %T", signal.Body[0])
			continue
		}
		trackId, ok := signal.Body[1].(int32)
		if !ok {
			log.Warnf("classifications: unexpected TrackId type %T", signal.Body[1])
			continue
		}
		what, ok := signal.Body[3].(string)
		if !ok {
			log.Warnf("classifications: unexpected What type %T", signal.Body[3])
			continue
		}
		confidence, ok := signal.Body[4].(int32)
		if !ok {
			log.Warnf("classifications: unexpected Confidence type %T", signal.Body[4])
			continue
		}
		confident, ok := signal.Body[13].(bool)
		if !ok {
			log.Warnf("classifications: unexpected Confident type %T", signal.Body[13])
			continue
		}

		frameCh <- &FrameData{
			Classification: &ClassificationEvent{
				ClipId:     clipId,
				TrackId:    trackId,
				What:       what,
				Confidence: confidence,
				Live:       live,
				Time:       time.Now(),
				Confident:  confident,
			},
		}
	}
}

// Set up and handle page requests.
func main() {
	args := procArgs()

	log = logging.NewLogger(args.LogLevel)
	idleTimeout = args.IdleTimeout

	log.Printf("running version: %s", version)

	config, err := goconfig.New(configDir)
	if err != nil {
		log.Fatal(err)
		return
	}

	router := mux.NewRouter()
	router.Use(trackActivity)
	lastRequest.Store(time.Now().UnixNano())

	// Serve up static content.
	static := managementinterface.StaticFS()
	router.PathPrefix("/static/").Handler(http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	router.Handle("/ws", websocket.Handler(WebsocketServer))
	router.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		favicon, err := fs.ReadFile(static, "favicon.ico")
		if err != nil {
			http.Error(w, "Favicon not found", http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "image/x-icon")
		w.WriteHeader(http.StatusOK)
		w.Write(favicon)
	})

	go sendFrameToSockets()
	go listenForClassifications()
	// UI handlers.
	router.HandleFunc("/", managementinterface.IndexHandler).Methods("GET")
	router.HandleFunc("/wifi-networks", managementinterface.WifiNetworkHandler).Methods("GET")
	router.HandleFunc("/network", managementinterface.NetworkHandler).Methods("GET")
	router.HandleFunc("/interface-status/{name:[a-zA-Z0-9-* ]+}", managementinterface.CheckInterfaceHandler).Methods("GET")
	router.HandleFunc("/disk-memory", managementinterface.DiskMemoryHandler).Methods("GET")
	router.HandleFunc("/audiorecording", managementinterface.GenAudioRecordingHandler(config)).Methods("GET")             // Form to view and/or set audio recording manually.
	router.HandleFunc("/low-power-thermal-recording", managementinterface.LowPowerThermalRecordingHandler).Methods("GET") // Form to view and/or set audio recording manually.
	router.HandleFunc("/location", managementinterface.GenLocationHandler(config)).Methods("GET")                         // Form to view and/or set location manually.
	router.HandleFunc("/clock", managementinterface.TimeHandler).Methods("GET")                                           // Form to view and/or adjust time settings.
	router.HandleFunc("/about", managementinterface.AboutHandlerGen(config)).Methods("GET")
	router.HandleFunc("/advanced", managementinterface.AdvancedMenuHandler).Methods("GET")
	router.HandleFunc("/camera", managementinterface.CameraHandler).Methods("GET")
	router.HandleFunc("/camera/snapshot", managementinterface.CameraSnapshot).Methods("GET")
	router.HandleFunc("/rename", managementinterface.Rename).Methods("GET")
	router.HandleFunc("/config", managementinterface.Config).Methods("GET")
	router.HandleFunc("/audiobait", managementinterface.Audiobait).Methods("GET")
	router.HandleFunc("/modem", managementinterface.Modem).Methods("GET")
	router.HandleFunc("/battery", managementinterface.Battery).Methods("GET")
	router.HandleFunc("/trap", managementinterface.Trap).Methods("GET")
	router.HandleFunc("/logs", managementinterface.Logs).Methods("GET")
	router.HandleFunc("/logs/download", managementinterface.DownloadLogs).Methods("GET")
	router.HandleFunc("/battery-csv", managementinterface.DownloadBatteryCSV).Methods("GET")
	router.HandleFunc("/temperature-csv", managementinterface.DownloadTemperatureCSV).Methods("GET")

	// API
	apiRouter := router.PathPrefix("/api").Subrouter()
	apiObj, err := api.NewAPI(apiRouter, config, version, log)
	if err != nil {
		log.Fatal(err)
		return
	}
	apiRouter.HandleFunc("/device-info", apiObj.GetDeviceInfo).Methods("GET")
	apiRouter.HandleFunc("/recordings", apiObj.GetRecordings).Methods("GET")
	apiRouter.HandleFunc("/recording/{id}", apiObj.GetRecording).Methods("GET")
	apiRouter.HandleFunc("/recording/{id}", apiObj.DeleteRecording).Methods("DELETE")
	// TODO if sidekick isn't using this remove it
	apiRouter.HandleFunc("/camera/snapshot", apiObj.TakeSnapshot).Methods("PUT")
	apiRouter.HandleFunc("/camera/snapshot-recording", apiObj.TakeSnapshotRecording).Methods("PUT")
	apiRouter.HandleFunc("/signal-strength", apiObj.GetSignalStrength).Methods("GET")
	apiRouter.HandleFunc("/reregister", apiObj.Reregister).Methods("POST")
	apiRouter.HandleFunc("/reregister-authorized", apiObj.ReregisterAuthorized).Methods("POST")
	apiRouter.HandleFunc("/reboot", apiObj.Reboot).Methods("POST")
	apiRouter.HandleFunc("/config", apiObj.GetConfig).Methods("GET")
	apiRouter.HandleFunc("/config", apiObj.SetConfig).Methods("POST")
	apiRouter.HandleFunc("/clear-config-section", apiObj.ClearConfigSection).Methods("POST")
	apiRouter.HandleFunc("/location", apiObj.SetLocation).Methods("POST") // Set location via a POST request.
	apiRouter.HandleFunc("/location", apiObj.GetLocation).Methods("GET")  // Get location via a POST request.
	apiRouter.HandleFunc("/clock", apiObj.GetClock).Methods("GET")
	apiRouter.HandleFunc("/clock", apiObj.PostClock).Methods("POST")
	apiRouter.HandleFunc("/version", apiObj.GetVersion).Methods("GET")
	apiRouter.HandleFunc("/event-keys", apiObj.GetEventKeys).Methods("GET")
	apiRouter.HandleFunc("/events", apiObj.GetEvents).Methods("GET")
	apiRouter.HandleFunc("/events", apiObj.DeleteEvents).Methods("DELETE")
	apiRouter.HandleFunc("/trigger-trap", apiObj.TriggerTrap).Methods("PUT")
	apiRouter.HandleFunc("/trap/restart", apiObj.RestartTrap).Methods("POST")
	apiRouter.HandleFunc("/trap/stop", apiObj.StopTrap).Methods("POST")
	apiRouter.HandleFunc("/trap/release-spool", apiObj.ReleaseTrapSpool).Methods("POST")
	apiRouter.HandleFunc("/trap/reset-spool", apiObj.ResetTrapSpool).Methods("POST")
	apiRouter.HandleFunc("/trap/door/{door:[12]}/open", apiObj.OpenTrapDoor).Methods("POST")
	apiRouter.HandleFunc("/trap/door/{door:[12]}/close", apiObj.CloseTrapDoor).Methods("POST")
	apiRouter.HandleFunc("/trap/cage/{command:hold|release|kill|wait|escaped|killed}", apiObj.CageCommand).Methods("POST")
	apiRouter.HandleFunc("/trap/history", apiObj.GetTrapHistory).Methods("GET")
	apiRouter.HandleFunc("/trap/status", apiObj.GetTrapStatus).Methods("GET")
	apiRouter.HandleFunc("/trap/status/events", apiObj.TrapStatusEvents).Methods("GET")
	apiRouter.HandleFunc("/check-salt-connection", apiObj.CheckSaltConnection).Methods("GET")
	apiRouter.HandleFunc("/salt-update", apiObj.StartSaltUpdate).Methods("POST")
	apiRouter.HandleFunc("/salt-update", apiObj.GetSaltUpdateState).Methods("GET")
	apiRouter.HandleFunc("/auto-update", apiObj.GetSaltAutoUpdate).Methods("GET")
	apiRouter.HandleFunc("/auto-update", apiObj.PostSaltAutoUpdate).Methods("POST")
	apiRouter.HandleFunc("/audiobait", apiObj.GetAudiobait).Methods("GET")
	apiRouter.HandleFunc("/play-test-sound", apiObj.PlayTestSound).Methods("POST")
	apiRouter.HandleFunc("/play-audiobait-sound", apiObj.PlayAudiobaitSound).Methods("POST")
	apiRouter.HandleFunc("/logs", apiObj.GetServiceLogs).Methods("GET")
	apiRouter.HandleFunc("/service", apiObj.GetServiceStatus).Methods("GET")
	apiRouter.HandleFunc("/service-restart", apiObj.RestartService).Methods("POST")
	apiRouter.HandleFunc("/modem", apiObj.GetModem).Methods("GET")
	apiRouter.HandleFunc("/salt-grains", apiObj.GetSaltGrains).Methods("GET")
	apiRouter.HandleFunc("/salt-grains", apiObj.SetSaltGrains).Methods("POST")
	apiRouter.HandleFunc("/modem/apn", apiObj.SetAPN).Methods("POST")
	apiRouter.HandleFunc("/modem-stay-on-for", apiObj.ModemStayOnFor).Methods("POST")
	apiRouter.HandleFunc("/battery", apiObj.GetBattery).Methods("GET")
	apiRouter.HandleFunc("/battery/config", apiObj.GetBatteryConfig).Methods("GET")
	apiRouter.HandleFunc("/battery/config", apiObj.SetBatteryConfig).Methods("POST")
	apiRouter.HandleFunc("/battery/config", apiObj.ClearBatteryConfig).Methods("DELETE")
	apiRouter.HandleFunc("/test-videos", apiObj.GetTestVideos).Methods("GET")
	apiRouter.HandleFunc("/play-test-video", apiObj.PlayTestVideo).Methods("POST")
	apiRouter.HandleFunc("/playing-test-video", apiObj.IsPlaying).Methods("GET")
	apiRouter.HandleFunc("/classifier-ready", apiObj.ClassifierIsReady).Methods("GET")
	apiRouter.HandleFunc("/upload-test-recording", apiObj.UploadTestRecording).Methods("POST")
	apiRouter.HandleFunc("/network/interfaces", apiObj.GetNetworkInterfaces).Methods("GET")
	apiRouter.HandleFunc("/network/wifi", apiObj.ScanWifiNetwork).Methods("GET")
	apiRouter.HandleFunc("/network/wifi", apiObj.ConnectToWifi).Methods("POST")
	apiRouter.HandleFunc("/network/wifi/save", apiObj.SaveWifiNetwork).Methods("POST")
	apiRouter.HandleFunc("/network/wifi/saved", apiObj.GetSavedWifiNetworks).Methods("GET")
	apiRouter.HandleFunc("/network/wifi/saved", apiObj.GetSavedWifiNetworks).Methods("GET")
	apiRouter.HandleFunc("/network/wifi/forget", apiObj.ForgetWifiNetwork).Methods("DELETE")
	apiRouter.HandleFunc("/network/wifi/current", apiObj.GetCurrentWifiNetwork).Methods("GET")
	apiRouter.HandleFunc("/network/wifi/current", apiObj.DisconnectFromWifi).Methods("DELETE")
	apiRouter.HandleFunc("/network/hotspot", apiObj.GetHotspotInterface).Methods("GET")
	apiRouter.HandleFunc("/network/hotspot", apiObj.SetHotspotInterface).Methods("POST")
	apiRouter.HandleFunc("/wifi-check", apiObj.CheckWifiInternetConnection).Methods("GET")
	apiRouter.HandleFunc("/modem-check", apiObj.CheckModemInternetConnection).Methods("GET")
	apiRouter.HandleFunc("/wifi-networks", apiObj.GetWifiNetworks).Methods("GET")
	apiRouter.HandleFunc("/wifi-networks", apiObj.PostWifiNetwork).Methods("POST")
	apiRouter.HandleFunc("/wifi-networks", apiObj.DeleteWifiNetwork).Methods("Delete")
	apiRouter.HandleFunc("/wifi-network-scan", apiObj.ScanWifiNetwork).Methods("GET")
	apiRouter.HandleFunc("/enable-wifi", apiObj.EnableWifi).Methods("POST")
	apiRouter.HandleFunc("/enable-hotspot", apiObj.EnableHotspot).Methods("POST")
	apiRouter.HandleFunc("/wifi-status", apiObj.GetConnectionStatus).Methods("GET")
	apiRouter.HandleFunc("/upload-logs", apiObj.UploadLogs).Methods("PUT")
	apiRouter.HandleFunc("/erase-flash", apiObj.EraseFlash).Methods("POST")

	apiRouter.HandleFunc("/audiorecording", apiObj.SetAudioRecording).Methods("POST")
	apiRouter.HandleFunc("/audiorecording", apiObj.GetAudioRecording).Methods("GET")
	apiRouter.HandleFunc("/audio/long-recording", apiObj.TakeLongAudioRecording).Methods("PUT")
	apiRouter.HandleFunc("/audio/test-recording", apiObj.TakeTestAudioRecording).Methods("PUT")
	apiRouter.HandleFunc("/audio/audio-status", apiObj.AudioRecordingStatus).Methods("GET")
	apiRouter.HandleFunc("/audio/recordings", apiObj.GetAudioRecordings).Methods("GET")

	apiRouter.HandleFunc("/offload-status", apiObj.RecordingOffloadStatus).Methods("GET")
	apiRouter.HandleFunc("/cancel-offload", apiObj.CancelOffload).Methods("PUT")
	apiRouter.HandleFunc("/thermal/long-test-recording", apiObj.TakeLongTestThermalRecording).Methods("PUT")
	apiRouter.HandleFunc("/thermal/short-test-recording", apiObj.TakeLowPowerTestThermalRecording).Methods("PUT")
	apiRouter.HandleFunc("/thermal/thermal-status", apiObj.TestThermalRecordingStatus).Methods("GET")
	apiRouter.HandleFunc("/offload-now", apiObj.ForceRp2040Offload).Methods("PUT")
	apiRouter.HandleFunc("/serve-frames-now", apiObj.PrioritiseFrameServe).Methods("PUT")

	apiRouter.Use(basicAuth)

	apiObj.KeepAwake = keepAwake
	apiRouter.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			keepAwake()
			next.ServeHTTP(w, r)
		})
	})
	go api.ListenForTrapStatus()

	// Handle the frame listener in a separate goroutine
	go handleFrameListenerLoop()

	listener, socketActivated, err := httpListener()
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Handler: router}
	// Closed once srv has been shut down and the requests in progress have finished.
	shutDown := make(chan struct{})
	if socketActivated {
		log.Printf("listening on %s, socket activated", listener.Addr())
		go func() {
			shutdownWhenIdle(srv)
			close(shutDown)
		}()
	} else {
		log.Printf("listening on %s", listener.Addr())
	}
	if err := srv.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	// Serve returns as soon as Shutdown is called, so wait for it to finish.
	<-shutDown
	// The frame socket's listener doesn't get to remove it, as nothing returns.
	os.Remove(frameSocket)
}

func handleFrameListenerLoop() {
	for {
		err := handleFrameListener()
		log.Errorf("Error handling frame listener: %v", err)
		log.Info("Will retry connection in 5 seconds")
		time.Sleep(5 * time.Second)
	}
}

// activeConn tracks whichever connection is currently feeding frameCh.
// A "thermal-recorder-py" connection (test video playback) is allowed to
// take over from whatever is currently connected; anything else is rejected
// while a connection is active.
type activeConn struct {
	source string
	abort  chan struct{}
	done   chan struct{}
}

var (
	activeMu sync.Mutex
	active   *activeConn
)

func handleFrameListener() error {
	// Remove old frame socket
	if err := os.Remove(frameSocket); err != nil && !os.IsNotExist(err) {
		log.Errorf("Couldn't remove frame socket '%s'", frameSocket)
		return err
	}

	// Make new socket
	listener, err := net.Listen("unix", frameSocket)
	if err != nil {
		log.Errorf("Couldn't make socket '%s'", frameSocket)
		return err
	}
	defer listener.Close()
	unixListener := listener.(*net.UnixListener)

	for {
		activeMu.Lock()
		ac := active
		activeMu.Unlock()

		if ac != nil && ac.source != "tc2-agent" {
			// A non-tc2-agent source (e.g. thermal-recorder-py) is
			// streaming and can't be preempted; stop accepting new
			// connections until it disconnects.
			<-ac.done
			continue
		}

		if ac == nil {
			// Prioritise frames if there are no active clients
			log.Info("Waiting for frames from tc2-agent")
			deadLineDuration := 5 * time.Second
			if hasActiveClients() {
				deadLineDuration = 30 * time.Second
				tc2AgentDbus, err := GetTC2AgentDbus()
				if err != nil {
					log.Error("Failed to get TC2AgentDbus")
				} else {
					var result string
					if err := tc2AgentDbus.Call("org.cacophony.TC2Agent.prioritiseframeserve", 0).Store(&result); err != nil {
						log.Errorf("Failed to request frame serve priority from rp2040, %s", result)
					}
				}
			}
			unixListener.SetDeadline(time.Now().Add(deadLineDuration))
		} else {
			// tc2-agent already streaming; keep listening (without a
			// deadline) for a possible thermal-recorder-py connection
			unixListener.SetDeadline(time.Time{})
		}

		// Wait for and accept connection
		conn, err := listener.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				log.Info("Socket accept timed out, retrying...")
				continue
			}
			log.Errorf("Socket accept failed: %v", err)
			return err
		}

		go handleIncomingConn(conn)
	}
}

// handleIncomingConn reads a new connection's header, decides whether it
// should become the active frame source, and if so hands it off to
// handleConn. A "thermal-recorder-py" connection preempts whatever is
// currently active; any other source is rejected while one is active.
func handleIncomingConn(conn net.Conn) {
	reader := bufio.NewReader(conn)
	header, err := headers.ReadHeaderInfo(reader)
	if err != nil {
		log.Errorf("Failed to read header from new connection: %v", err)
		conn.Close()
		return
	}

	source := header.Source()
	if source == "" {
		source = "tc2-agent"
	}

	ac := &activeConn{source: source, abort: make(chan struct{}), done: make(chan struct{})}

	activeMu.Lock()
	if active != nil {
		// thermal-recorder takes preference as this will be a test video
		if source == "tc2-agent" {
			activeMu.Unlock()
			log.Infof("Rejecting connection from %s, %s is already connected", source, active.source)
			conn.Close()
			return
		}
		log.Infof("%s connected, disconnecting current %s connection", source, active.source)
		close(active.abort)
		prevDone := active.done
		activeMu.Unlock()
		<-prevDone
		activeMu.Lock()
	}
	active = ac
	activeMu.Unlock()

	log.Printf("connection from %s: %s %s (%dx%d@%dfps) frame size %d", source, header.Brand(), header.Model(), header.ResX(), header.ResY(), header.FPS(), header.FrameSize())

	err = handleConn(conn, reader, header, ac.abort)

	// connection finished if still the active connection then active becomes nil
	activeMu.Lock()
	if active == ac {
		active = nil
	}
	activeMu.Unlock()
	close(ac.done)

	frameCh <- &FrameData{Disconnected: true}
	log.Infof("%s connection ended with: %v", source, err)
	connected.Store(false)
}

func handleConn(conn net.Conn, reader *bufio.Reader, hi *headers.HeaderInfo, abort <-chan struct{}) error {
	headerInfo = hi

	clearB := make([]byte, 5)
	if _, err := io.ReadFull(reader, clearB); err != nil {
		return err
	}

	// Unblock the read loop below if we're told to disconnect in favour of
	// a takeover connection.
	watcherDone := make(chan struct{})
	defer close(watcherDone)
	go func() {
		select {
		case <-abort:
			conn.Close()
		case <-watcherDone:
		}
	}()

	rawFrame := make([]byte, hi.FrameSize())
	frame := cptvframe.NewFrame(hi)
	frames := 0
	var lastFrame *FrameData
	connected.Store(true)
	for {
		_, err := io.ReadFull(reader, rawFrame)
		if err != nil {
			log.Println("Error reading frame ", err)
			return err
		}
		if !hasActiveClients() {
			continue
		}
		if err := lepton3.ParseRawFrame(rawFrame, frame, 0); err != nil {
			log.Println("Could not parse lepton3 frame", err)
		} else {
			lastFrame = &FrameData{
				Frame: frame,
			}
			frameCh <- lastFrame
			frames += 1
			if frames == 1 || frames%100 == 0 {
				log.Printf("Got %v frames\n", frames)
			}
		}

	}
}

func basicAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userPassEncoded := "YWRtaW46ZmVhdGhlcnM=" // admin:feathers base64 encoded.
		if r.Header.Get("Authorization") == "Basic "+userPassEncoded {
			next.ServeHTTP(w, r)
		} else {
			http.Error(w, "Forbidden", http.StatusForbidden)
		}
	})
}

type WebsocketRegistration struct {
	AtomicLock      uint32
	Socket          *websocket.Conn
	LastHeartbeatAt time.Time
}

func (socket *WebsocketRegistration) Inactive() bool {
	return time.Since(socket.LastHeartbeatAt) >= socketTimeout
}

type message struct {
	// the json tag means this will serialize as a lowercased field
	Type string `json:"type"`
	Data string `json:"data"`
	Uuid int64  `json:"uuid"`
}

func WebsocketServer(ws *websocket.Conn) {
	for {
		// Receive any messages from the client
		message := message{}
		if err := websocket.JSON.Receive(ws, &message); err != nil {
			// Probably EOF error, when there's no message.  Maybe could sleep, so we're not thrashing this?
		} else {
			// When we first get a connection, register the websocket and push it onto an array of websockets.
			// Occasionally go through the list and cull any that are no-longer sending heart-beats.
			if message.Type == "Register" {
				socketsLock.Lock()
				firstSocket := len(sockets) == 0
				sockets[message.Uuid] = &WebsocketRegistration{
					Socket:          ws,
					LastHeartbeatAt: time.Now(),
					AtomicLock:      0,
				}
				if !connected.Load() {
					_ = websocket.Message.Send(ws, "disconnected")
				}
				socketsLock.Unlock()
				if firstSocket {
					log.Print("Get new client register")
					{
						tc2AgentDbus, err := GetTC2AgentDbus()
						if err != nil {
							log.Println(err)
						}
						var isOffloading int
						var percentComplete int
						var secondsRemaining int
						var filesTotal int
						var filesRemaining int
						var eventsTotal int
						var eventsRemaining int
						err = tc2AgentDbus.Call("org.cacophony.TC2Agent.offloadstatus", 0).Store(&isOffloading, &percentComplete, &secondsRemaining, &filesTotal, &filesRemaining, &eventsTotal, &eventsRemaining)
						if err != nil {
							log.Println(err)
						}
						if isOffloading == 1 {
							log.Printf("rp2040 is offloading files")
							var result string
							err = tc2AgentDbus.Call("org.cacophony.TC2Agent.canceloffload", 0).Store(&result)
							if err != nil {
								log.Println(err)
							}
							log.Printf("requested offload cancellation")
						}
					}
					haveClients <- true
				}
			}
			if message.Type == "Heartbeat" {
				socketsLock.Lock()
				if socket, ok := sockets[message.Uuid]; ok {
					socket.LastHeartbeatAt = time.Now()
				}
				socketsLock.Unlock()
			}
		}
		time.Sleep(1 * time.Millisecond)
	}
}

type FrameInfo struct {
	Camera        map[string]interface{}
	Telemetry     cptvframe.Telemetry
	Calibration   map[string]interface{}
	BinaryVersion string
	AppVersion    string
	Mode          string
	Tracks        []map[string]interface{}
}

func sendFrameToSockets() {
	frameNum := 0
	var lastFrame *FrameData

	for {
		// NOTE: Only bother with this work if we have clients connected.
		lastFrame = <-frameCh

		if hasActiveClients() {
			if lastFrame.Disconnected {
				socketsLock.RLock()
				for uuid, socket := range sockets {
					go func(socket *WebsocketRegistration, uuid int64, frameNum int) {
						// If the socket is busy sending the previous frame,
						// don't block, just move on to the next socket.
						if atomic.CompareAndSwapUint32(&socket.AtomicLock, 0, 1) {
							_ = websocket.Message.Send(socket.Socket, "disconnected")
							atomic.StoreUint32(&socket.AtomicLock, 0)
						} else {
							time.Sleep(100 * time.Millisecond)
						}
					}(socket, uuid, frameNum)
				}
				socketsLock.RUnlock()
			} else if lastFrame.Classification != nil {
				classificationJson, _ := json.Marshal(struct {
					Type           string              `json:"type"`
					Classification ClassificationEvent `json:"classification"`
				}{Type: "Classification", Classification: *lastFrame.Classification})
				socketsLock.RLock()
				for uuid, socket := range sockets {
					go func(socket *WebsocketRegistration, uuid int64) {
						// If the socket is busy sending a frame, skip this round rather than block.
						if atomic.CompareAndSwapUint32(&socket.AtomicLock, 0, 1) {
							_ = websocket.Message.Send(socket.Socket, string(classificationJson))
							atomic.StoreUint32(&socket.AtomicLock, 0)
						}
					}(socket, uuid)
				}
				socketsLock.RUnlock()
			} else {
				// Make the frame info
				buffer := bytes.NewBuffer(make([]byte, 0))
				frameInfo := FrameInfo{
					Camera:    map[string]interface{}{"ResX": headerInfo.ResX(), "ResY": headerInfo.ResY()},
					Telemetry: lastFrame.Frame.Status,
					Tracks:    lastFrame.Tracks,
				}
				frameInfoJson, _ := json.Marshal(frameInfo)
				frameInfoLen := len(frameInfoJson)
				// Write out the length of the frameInfo json as a u16
				_ = binary.Write(buffer, binary.LittleEndian, uint16(frameInfoLen))
				_ = binary.Write(buffer, binary.LittleEndian, frameInfoJson)
				for _, row := range lastFrame.Frame.Pix {
					_ = binary.Write(buffer, binary.LittleEndian, row)
				}
				// Send the buffer back to the client
				frameBytes := buffer.Bytes()
				socketsLock.RLock()
				for uuid, socket := range sockets {
					go func(socket *WebsocketRegistration, uuid int64, frameNum int) {
						// If the socket is busy sending the previous frame,
						// don't block, just move on to the next socket.
						if atomic.CompareAndSwapUint32(&socket.AtomicLock, 0, 1) {
							_ = websocket.Message.Send(socket.Socket, frameBytes)
							atomic.StoreUint32(&socket.AtomicLock, 0)
						} else {
							// Locked, skip this frame to let client catch up.
							log.Println("Skipping frame for", uuid, frameNum)
						}
					}(socket, uuid, frameNum)
				}
				socketsLock.RUnlock()
				frameNum = lastFrame.Frame.Status.FrameCount
			}
			var socketsToRemove []int64
			socketsLock.RLock()
			for uuid, socket := range sockets {
				if socket.Inactive() {
					socketsToRemove = append(socketsToRemove, uuid)
				}
			}
			socketsLock.RUnlock()
			if len(socketsToRemove) != 0 {
				socketsLock.Lock()
				for _, socketUuid := range socketsToRemove {
					socket := sockets[socketUuid]
					delete(sockets, socketUuid)
					go func(socket *WebsocketRegistration, uuid int64) {
						log.Println("Dropping old socket", uuid)
						_ = socket.Socket.Close()
						log.Println("Dropped old socket", uuid)
					}(socket, socketUuid)
				}
				socketsLock.Unlock()
			}
		} else {
			log.Print("Wait for new client camera register")
			<-haveClients
		}
	}
}

type FrameData struct {
	Disconnected   bool
	Frame          *cptvframe.Frame
	Tracks         []map[string]interface{}
	Classification *ClassificationEvent
}

// ClassificationEvent is a single tracking/classification update, either a
// live in-progress guess (Live == true, from the Tracking signal) or a
// finalized result (Live == false, from the TrackingReprocessed signal).
type ClassificationEvent struct {
	ClipId     int32
	TrackId    int32
	What       string
	Confidence int32
	Live       bool
	Time       time.Time
	Confident  bool
}

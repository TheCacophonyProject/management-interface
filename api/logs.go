package api

import (
	"compress/gzip"
	"fmt"
	"net/http"
	"os/exec"
	"strconv"
)

// maxLogHours is the most hours back that logs can be asked for.
const maxLogHours = 24 * 366

// maxLogLines is the most lines a download has, as journalctl is slow on the cameras
// (about 5000 lines a second). If there are more, the oldest are left out.
const maxLogLines = 20000

// DownloadLogs sends the newest maxLogLines lines of the journal from the last `hours` hours,
// newest first, as a gzipped text file.
func (api *ManagementAPI) DownloadLogs(w http.ResponseWriter, r *http.Request) {
	hours, err := strconv.Atoi(r.URL.Query().Get("hours"))
	if err != nil || hours < 1 || hours > maxLogHours {
		http.Error(w, fmt.Sprintf("hours must be a whole number from 1 to %d", maxLogHours), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=logs-last-%d-hours.log.gz", hours))
	gz := gzip.NewWriter(w)
	cmd := exec.CommandContext(r.Context(), "journalctl", "--no-pager", "--since", fmt.Sprintf("%d hours ago", hours), "-r", "-n", strconv.Itoa(maxLogLines))
	cmd.Stdout = gz
	if err := cmd.Run(); err != nil {
		log.Printf("Failed to send logs: %v", err)
	}
	gz.Close()
}

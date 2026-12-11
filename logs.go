package managementinterface

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxLogHours is the most hours back that logs can be asked for.
const maxLogHours = 24 * 366

var journalDirs = []string{"/var/log/journal", "/run/log/journal"}

// maxLogLines is the most lines a download has. If there are more, only the newest are
// kept. journalctl makes about 5000 lines a second on the cameras, so this keeps the
// preparation time to around 20 seconds.
const maxLogLines = 100000

// Logs shows the page with the log download buttons.
func Logs(w http.ResponseWriter, r *http.Request) {
	executeTemplate(w, "logs.html", nil)
}

// DownloadLogs sends the journal for the requested number of hours back as a gzipped text file, with at most
// maxLogLines of the newest lines. If lines were left out the X-Logs-Truncated header is set.
// The logs are prepared before anything is sent, so a failure can be reported as an error.
func DownloadLogs(w http.ResponseWriter, r *http.Request) {
	hours, err := strconv.Atoi(r.URL.Query().Get("hours"))
	if err != nil || hours < 1 || hours > maxLogHours {
		http.Error(w, fmt.Sprintf("hours must be a whole number from 1 to %d", maxLogHours), http.StatusBadRequest)
		return
	}
	since := time.Now().Add(-time.Duration(hours) * time.Hour)

	var out bytes.Buffer
	truncated, err := writeJournal(r, &out, since)
	if err != nil {
		log.Printf("failed to read logs: %v", err)
		http.Error(w, "failed to read logs", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=logs-last-%d-hours.log.gz", hours))
	w.Header().Set("Content-Length", strconv.Itoa(out.Len()))
	if truncated {
		w.Header().Set("X-Logs-Truncated", strconv.Itoa(maxLogLines))
	}
	if _, err := w.Write(out.Bytes()); err != nil {
		log.Printf("failed to send logs: %v", err)
	}
}

// writeJournal writes the newest maxLogLines journal lines since the given time, gzipped, to
// out. It returns whether there were that many lines, so some older ones may have been left out.
func writeJournal(r *http.Request, out io.Writer, since time.Time) (truncated bool, err error) {
	args := []string{"--no-pager", "--since", since.Format("2006-01-02 15:04:05"), "-r", "-n", strconv.Itoa(maxLogLines)}
	args = append(args, journalFileArgs(since)...)
	cmd := exec.CommandContext(r.Context(), "journalctl", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}

	raw, readErr := io.ReadAll(stdout)
	waitErr := cmd.Wait()
	if readErr != nil {
		return false, readErr
	}
	if waitErr != nil {
		return false, waitErr
	}

	// journalctl gave the newest lines first, as that's the only way it gives the newest
	// maxLogLines since a time. Put them back in time order.
	lines := reverseLines(raw)
	gz := gzip.NewWriter(out)
	if _, err := gz.Write(lines); err != nil {
		return false, err
	}
	n := bytes.Count(lines, []byte{'\n'})
	return n >= maxLogLines, gz.Close()
}

// reverseLines reverses the order of the lines in b.
func reverseLines(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	if b[len(b)-1] != '\n' {
		b = append(bytes.Clone(b), '\n')
	}
	lines := bytes.SplitAfter(b, []byte{'\n'})
	lines = lines[:len(lines)-1] // The empty piece after the last newline.
	slices.Reverse(lines)
	return bytes.Join(lines, nil)
}

// journalFileArgs returns --file arguments for the journal files that can have entries
// since the given time, as opening all of them is slow. It returns nothing (so journalctl
// reads everything) if no files are found.
func journalFileArgs(since time.Time) []string {
	var args []string
	for _, dir := range journalDirs {
		filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.Contains(d.Name(), ".journal") {
				return nil
			}
			// A file's last modification is its last entry.
			if info, err := d.Info(); err == nil && info.ModTime().After(since.Add(-time.Hour)) {
				args = append(args, "--file", path)
			}
			return nil
		})
	}
	return args
}

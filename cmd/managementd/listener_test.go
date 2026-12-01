package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"testing"
)

func TestSystemdListenFDs(t *testing.T) {
	for _, test := range []struct {
		name                string
		listenPID, listenFD string
		want                int
	}{
		{"socket activated", "123", "1", 1},
		{"not socket activated", "", "", 0},
		{"for another process", "456", "1", 0},
		{"invalid count", "123", "x", 0},
		{"negative count", "123", "-1", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := systemdListenFDs(test.listenPID, test.listenFD, 123); got != test.want {
				t.Errorf("got %d, want %d", got, test.want)
			}
		})
	}
}

// TestHTTPListenerFromSystemd passes a listening socket to a child process as fd 3,
// the way systemd does, and checks that the child serves HTTP on it.
func TestHTTPListenerFromSystemd(t *testing.T) {
	if os.Getenv("TEST_SOCKET_ACTIVATED_CHILD") == "1" {
		// The test only gets a response if this uses the socket on fd 3, not port 80.
		l, socketActivated, err := httpListener()
		if err != nil || !socketActivated {
			fmt.Println("socket activated:", socketActivated, "error:", err)
			os.Exit(1)
		}
		http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "socket activated")
		}))
		return
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	f, err := l.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// sh sets LISTEN_PID to its own pid, which exec keeps for the test binary.
	cmd := exec.Command("sh", "-c", `LISTEN_PID=$$ exec "$0" -test.run '^TestHTTPListenerFromSystemd$'`, os.Args[0])
	cmd.Env = append(os.Environ(), "TEST_SOCKET_ACTIVATED_CHILD=1", "LISTEN_FDS=1")
	cmd.ExtraFiles = []*os.File{f} // Becomes fd 3.
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()
	// Close our copies so only the child is accepting connections.
	f.Close()
	l.Close()

	resp, err := http.Get("http://" + l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "socket activated" {
		t.Errorf("got %q", body)
	}
}

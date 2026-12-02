package main

import (
	"fmt"
	"net"
	"os"
	"strconv"
)

const (
	// httpPort is the port the web interface and API are served on. It's also set in
	// managementd.socket and advertised in managementd-avahi.service.
	httpPort = 80
	// listenFDsStart is the first file descriptor systemd passes to a socket activated service.
	listenFDsStart = 3
)

// httpListener returns the socket that managementd.socket listens on, when systemd
// started managementd because something connected to it, and whether it did.
// Otherwise (e.g. when run by hand) it listens on httpPort itself.
func httpListener() (l net.Listener, socketActivated bool, err error) {
	n := systemdListenFDs(os.Getenv("LISTEN_PID"), os.Getenv("LISTEN_FDS"), os.Getpid())
	// So that they aren't passed on to the commands managementd runs.
	os.Unsetenv("LISTEN_PID")
	os.Unsetenv("LISTEN_FDS")
	os.Unsetenv("LISTEN_FDNAMES")
	if n == 0 {
		l, err := net.Listen("tcp", fmt.Sprintf(":%d", httpPort))
		return l, false, err
	}
	if n > 1 {
		log.Warnf("systemd passed %d sockets, only using the first", n)
	}
	f := os.NewFile(listenFDsStart, "managementd.socket")
	// FileListener dups the file descriptor (close-on-exec), so the original can be closed.
	defer f.Close()
	l, err = net.FileListener(f)
	if err != nil {
		return nil, true, fmt.Errorf("using the socket from systemd: %w", err)
	}
	return l, true, nil
}

// systemdListenFDs returns how many sockets systemd passed to this process, given
// the LISTEN_PID and LISTEN_FDS environment variables, as described in sd_listen_fds(3).
func systemdListenFDs(listenPID, listenFDs string, pid int) int {
	if p, err := strconv.Atoi(listenPID); err != nil || p != pid {
		return 0
	}
	n, err := strconv.Atoi(listenFDs)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

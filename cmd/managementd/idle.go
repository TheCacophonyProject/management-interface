package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"
)

var (
	// When started by systemd's socket activation, managementd exits once it has
	// had no requests and no connected clients for this long, and is started again
	// by the next connection to its socket. Zero or less means it never exits.
	idleTimeout = 10 * time.Minute

	requestsInFlight atomic.Int64
	lastRequest      atomic.Int64 // Unix nanoseconds.
)

// trackActivity records requests, so managementd knows when it's idle. This
// includes websockets, which are requests that last as long as the client is
// connected.
func trackActivity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestsInFlight.Add(1)
		defer func() {
			lastRequest.Store(time.Now().UnixNano())
			requestsInFlight.Add(-1)
		}()
		next.ServeHTTP(w, r)
	})
}

// isIdle reports whether managementd has been unused for idleTimeout. Websocket
// clients are also counted by requestsInFlight, as each one is a request that lasts
// as long as it's connected, but hasActiveClients is checked too to be safe.
func isIdle() bool {
	return requestsInFlight.Load() == 0 && !hasActiveClients() &&
		time.Since(time.Unix(0, lastRequest.Load())) > idleTimeout
}

// shutdownWhenIdle shuts the server down when nothing has used it for idleTimeout,
// and returns once requests that were still in progress have finished. It returns
// straight away, without shutting down, if idleTimeout is zero or less.
// Nothing on the device needs managementd unless someone is using its web
// interface or API, so it needn't keep running (and tc2-agent needn't keep
// serving it frames) the rest of the time. systemd keeps listening on its
// socket, and starts it again for the next connection.
func shutdownWhenIdle(srv *http.Server) {
	if idleTimeout <= 0 {
		log.Printf("not exiting when idle")
		return
	}
	for range time.Tick(min(idleTimeout/10, time.Minute)) {
		if !isIdle() {
			continue
		}
		log.Printf("no requests or clients for %s, exiting until the next connection", idleTimeout)
		// No timeout: this only waits for requests that arrived just as managementd
		// became idle, and they should be allowed to finish (exiting would also kill
		// any commands they've started). Meanwhile new connections wait in systemd's
		// socket, and start managementd again once it has exited.
		if err := srv.Shutdown(context.Background()); err != nil {
			log.Errorf("shutting down: %v", err)
		}
		return
	}
}

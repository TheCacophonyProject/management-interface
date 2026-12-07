package main

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIsIdle(t *testing.T) {
	defer func(old time.Duration) { idleTimeout = old }(idleTimeout)
	idleTimeout = time.Minute

	lastRequest.Store(time.Now().UnixNano())
	if isIdle() {
		t.Error("idle straight after a request")
	}
	lastRequest.Store(time.Now().Add(-2 * time.Minute).UnixNano())
	if !isIdle() {
		t.Error("not idle after idleTimeout without requests")
	}

	// A request that is still being served, such as a websocket, keeps it busy,
	// however long ago the last one finished.
	started := make(chan struct{})
	release := make(chan struct{})
	handler := trackActivity(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	}))
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/ws", nil))
		close(done)
	}()
	<-started
	if isIdle() {
		t.Error("idle while a request is in flight")
	}
	close(release)
	<-done
	if isIdle() {
		t.Error("idle straight after a request finished")
	}
}

func TestShutdownWhenIdleDisabled(t *testing.T) {
	defer func(old time.Duration) { idleTimeout = old }(idleTimeout)
	idleTimeout = 0
	lastRequest.Store(time.Now().Add(-time.Hour).UnixNano())

	srv := &http.Server{}
	done := make(chan struct{})
	go func() {
		shutdownWhenIdle(srv)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdownWhenIdle didn't return with idleTimeout 0")
	}
	// The server wasn't shut down, so it can still serve.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	defer srv.Close()
	if _, err := http.Get("http://" + l.Addr().String()); err != nil {
		t.Errorf("server was shut down: %v", err)
	}
}

// TestShutdownWhenIdleWaitsForRequests checks that a request that's still in
// progress when managementd shuts down, such as one that arrived just as it became
// idle, is allowed to finish before shutdownWhenIdle returns and managementd exits.
func TestShutdownWhenIdleWaitsForRequests(t *testing.T) {
	defer func(old time.Duration) { idleTimeout = old }(idleTimeout)
	idleTimeout = 10 * time.Millisecond
	lastRequest.Store(time.Now().Add(-time.Hour).UnixNano())

	// Not wrapped by trackActivity, so it's idle while this request is in progress.
	started := make(chan struct{})
	release := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error)
	go func() { served <- srv.Serve(l) }()
	requested := make(chan error)
	go func() {
		resp, err := http.Get("http://" + l.Addr().String())
		if err == nil {
			resp.Body.Close()
		}
		requested <- err
	}()
	<-started

	shutDown := make(chan struct{})
	go func() {
		shutdownWhenIdle(srv)
		close(shutDown)
	}()
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("Serve returned %v", err)
	}
	select {
	case <-shutDown:
		t.Fatal("shutdownWhenIdle returned while a request was in progress")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-requested; err != nil {
		t.Errorf("request failed: %v", err)
	}
	select {
	case <-shutDown:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdownWhenIdle didn't return after the request finished")
	}
}

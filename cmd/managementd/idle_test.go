package main

import (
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

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestNodeRuntimeCloseDrainsHTTPBeforePaymentCleanup(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var paymentStateOpen atomic.Bool
	var observedClosedState atomic.Bool
	paymentStateOpen.Store(true)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		if !paymentStateOpen.Load() {
			observedClosedState.Store(true)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	server.Start()
	t.Cleanup(server.Close)

	runtime := &nodeRuntime{}
	runtime.registerHTTPServer(server.Config)
	runtime.addCleanup(func() { paymentStateOpen.Store(false) })
	requestDone := make(chan error, 1)
	go func() {
		response, err := http.Get(server.URL) // #nosec G107 -- loopback test server
		if err == nil {
			err = response.Body.Close()
		}
		requestDone <- err
	}()
	<-started
	closeDone := make(chan struct{})
	go func() {
		runtime.close()
		close(closeDone)
	}()
	earlyReturn := false
	select {
	case <-closeDone:
		earlyReturn = true
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("runtime close did not finish after the request drained")
	}
	if err := <-requestDone; err != nil && !errors.Is(err, http.ErrServerClosed) {
		t.Fatal(err)
	}
	if earlyReturn {
		t.Error("runtime close returned while an HTTP request was still in flight")
	}
	if observedClosedState.Load() {
		t.Error("in-flight request observed closed payment state")
	}
}

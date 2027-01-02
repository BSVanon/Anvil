package main

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/syndtr/goleveldb/leveldb"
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

func TestNodeRuntimeCloseStopsEnvelopeSweeper(t *testing.T) {
	output, _ := captureEngineLog(t, 20)
	warning := make(chan struct{}, 1)
	output.mu.Lock()
	output.failure = "expiring topic-rule pin recount failed (store read error); the count will be retried"
	output.recorded = warning
	output.mu.Unlock()

	cfg := &config.Config{}
	cfg.Node.DataDir = t.TempDir()
	rt := &nodeRuntime{cfg: cfg, logger: slog.Default()}
	rt.wireStores()
	rt.close()
	if _, err := rt.envStore.TopicRuleChecked("test-topic"); !errors.Is(err, leveldb.ErrClosed) {
		t.Fatalf("expected a closed envelope store after shutdown, got %v", err)
	}

	// Give the production 30-second ticker time to fire after shutdown.
	select {
	case <-warning:
		t.Fatalf("envelope sweeper reached the closed store: %s", output.String())
	case <-time.After(32 * time.Second):
	}
}

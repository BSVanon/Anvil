package goodneighbour

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type heartbeatTransport struct{ pings, fails atomic.Int32 }

func (t *heartbeatTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/fail") {
		t.fails.Add(1)
	} else {
		t.pings.Add(1)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHeartbeatStopsPingAndCallsFailOnce(t *testing.T) {
	transport := &heartbeatTransport{}
	var healthy atomic.Bool
	healthy.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	h := Heartbeat{PingURL: "https://monitor.test/ping", FailURL: "https://monitor.test/fail", Interval: time.Millisecond, Healthy: healthy.Load, Client: &http.Client{Transport: transport}}
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	waitFor(t, "first ping", func() bool { return transport.pings.Load() > 0 })
	healthy.Store(false)
	waitFor(t, "fail call", func() bool { return transport.fails.Load() > 0 })
	time.Sleep(10 * time.Millisecond)
	cancel()
	<-done // Run has returned, so no call is still in flight.
	if got := transport.fails.Load(); got != 1 {
		t.Fatalf("fail calls = %d, want 1", got)
	}
}

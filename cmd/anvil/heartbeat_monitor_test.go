package main

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/health"
)

type monitorTransport struct {
	paths chan string
}

func (t monitorTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	t.paths <- request.URL.Path
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
}

func TestDaemonHeartbeatStopsPingAndFailsOnceOnHeaderLag(t *testing.T) {
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)
	var headersHealthy atomic.Bool
	headersHealthy.Store(true)
	paths := make(chan string, 8)
	runtime := &nodeRuntime{
		cfg: &config.Config{
			Node: config.NodeConfig{DataDir: t.TempDir()},
			Monitor: config.MonitorConfig{
				PingURL: "https://monitor.test/ping", FailURL: "https://monitor.test/fail",
				PingInterval: "20ms", DiskFloorBytes: 1,
			},
		},
		goodNeighbour: goodneighbour.NewState(goodneighbour.Limits{}, nil),
		heartbeat: heartbeatDependencies{
			client:         &http.Client{Transport: monitorTransport{paths: paths}},
			headersHealthy: headersHealthy.Load,
			freeBytes:      func(string) (uint64, bool) { return 2, true },
		},
	}
	runtime.wireHeartbeat()
	defer runtime.close()

	select {
	case path := <-paths:
		if path != "/ping" {
			t.Fatalf("first heartbeat path=%q", path)
		}
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not ping while healthy")
	}
	headersHealthy.Store(false)
	select {
	case path := <-paths:
		if path != "/fail" {
			t.Fatalf("header lag request path=%q", path)
		}
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not call fail URL after header lag")
	}
	select {
	case path := <-paths:
		t.Fatalf("unhealthy heartbeat made another request: %q", path)
	case <-time.After(60 * time.Millisecond):
	}
}

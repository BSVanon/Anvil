package goodneighbour

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/topic"
)

func TestPropagationPathBlocksOnceAndResumesNextWindow(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	state := newState(Limits{SendsPerHostPerMinute: 1}, nil, func() time.Time { return now })
	netguard.Install()
	restore := netguard.SetOverlayTrafficHook(state)
	t.Cleanup(restore)

	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	send := func() error {
		_, err := (&topic.HTTPSOverlayBroadcastFacilitator{Client: http.DefaultClient}).Send(
			server.URL, &overlay.TaggedBEEF{Beef: []byte("beef"), Topics: []string{"tm_test"}},
		)
		return err
	}
	_ = send() // The test peer refuses, but the request reached it and counts.
	if err := send(); !errors.Is(err, netguard.ErrOverlaySendLimit) {
		t.Fatalf("second propagation error = %v", err)
	}
	if requests.Load() != 1 || !state.Tripped() {
		t.Fatalf("requests=%d tripped=%t", requests.Load(), state.Tripped())
	}

	now = now.Add(time.Minute)
	_ = send()
	if requests.Load() != 2 || state.Tripped() {
		t.Fatalf("next-window requests=%d tripped=%t", requests.Load(), state.Tripped())
	}
	snapshot := state.Snapshot()
	if len(snapshot.Hosts) != 1 || snapshot.Hosts[0].OverlaySends != 2 || snapshot.Hosts[0].Refusals != 2 {
		t.Fatalf("traffic snapshot = %+v", snapshot.Hosts)
	}
	if got := strings.Count(logs.String(), "good neighbour blocked overlay send"); got != 1 {
		t.Fatalf("block logs=%d, want 1: %s", got, logs.String())
	}
}

package gossip

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/testlog"
)

func TestLogLeakGossipEnvelopeDiagnostics(t *testing.T) {
	const topic = "private-peer-envelope-topic"
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	capture := testlog.Start(t)
	manager := classTestManager("class-peer", 1, 2)
	manager.logger = slog.Default()
	manager.store = store
	now := time.Now()
	for _, tc := range []struct {
		sender string
		at     time.Time
	}{
		{"class-peer", now},
		{"ordinary", now.Add(time.Hour)},
		{"ordinary", now},
	} {
		env := &envelope.Envelope{Type: "data", Topic: topic, Payload: "{}", Timestamp: tc.at.Unix(), TTL: 60}
		raw, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		if err := manager.onData(tc.sender, raw); err != nil {
			t.Fatal(err)
		}
	}
	logs := capture.Finish().AnvilLog
	for _, want := range []string{"class envelope dropped", "envelope dated in the future dropped", "envelope signature invalid", "error_class=other"} {
		if !strings.Contains(logs, want) {
			t.Errorf("missing %q in %s", want, logs)
		}
	}
	if strings.Contains(logs, topic) || strings.Contains(logs, "error=") {
		t.Errorf("raw frame topic or error in %s", logs)
	}
}

type seedLogSignals struct {
	slog.Handler
	connected, disconnected chan struct{}
}

func (s seedLogSignals) Handle(ctx context.Context, record slog.Record) error {
	err := s.Handler.Handle(ctx, record)
	var signal chan struct{}
	switch record.Message {
	case "seed peer connected":
		signal = s.connected
	case "seed peer disconnected, reconnecting":
		signal = s.disconnected
	}
	select {
	case signal <- struct{}{}:
	default:
	}
	return err
}

func TestLogLeakSeedConnectAndDisconnect(t *testing.T) {
	before := logaddr.Current()
	logaddr.SetMode(logaddr.Off)
	t.Cleanup(func() { logaddr.SetMode(before) })
	capture := testlog.Start(t)
	localWallet, _ := newIdentity(t)
	remoteWallet, _ := newIdentity(t)
	signals := seedLogSignals{
		Handler:   slog.Default().Handler(),
		connected: make(chan struct{}, 1), disconnected: make(chan struct{}, 1),
	}
	local := NewManager(ManagerConfig{Wallet: localWallet, Logger: slog.New(signals)})
	defer local.Stop()
	remote := NewManager(ManagerConfig{Wallet: remoteWallet, Logger: slog.Default()})
	defer remote.Stop()
	server := httptest.NewServer(remote.MeshHandler())
	defer server.Close()
	endpoint := websocketURL(server.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		local.ConnectSeedWithReconnect(ctx, endpoint, time.Hour)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-signals.connected:
	case <-ctx.Done():
		t.Fatal("seed did not finish connecting")
	}
	remote.Stop()
	select {
	case <-signals.disconnected:
	case <-ctx.Done():
		t.Fatal("seed disconnect did not reach the reconnect branch")
	}
	cancel()
	<-done
	logs := capture.Finish().AnvilLog
	for _, want := range []string{"seed peer connected", "seed peer disconnected"} {
		if !strings.Contains(logs, want) {
			t.Errorf("missing %q in %s", want, logs)
		}
	}
	if strings.Contains(logs, endpoint) {
		t.Errorf("raw seed endpoint in %s", logs)
	}
}

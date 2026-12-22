package gossip

import (
	"bytes"
	"context"
	"encoding/hex"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func admittedInboundPeer(t *testing.T, m *Manager, endpoint string) (*MeshPeer, string, *ec.PublicKey) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pk := key.PubKey()
	identity := hex.EncodeToString(pk.Compressed())
	mp := &MeshPeer{
		Peer: &auth.Peer{}, IdentityPK: pk, admitted: true, Direction: "inbound",
		Endpoint: endpoint, origKey: identity,
	}
	m.mu.Lock()
	m.peers[identity] = mp
	m.mu.Unlock()
	return mp, identity, pk
}

// A panic while handling one peer's frame is recovered at the per-peer dispatch
// point: the frame is dropped, that peer is closed, the log line is fixed text
// with no frame body, and another peer keeps being served.
func TestPeerFramePanicIsContained(t *testing.T) {
	logs := &syncLogBuffer{}
	m := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWalletForRandomKey(t),
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	defer m.Stop()
	bad, badID, badPK := admittedInboundPeer(t, m, "203.0.113.7:4001")
	good, goodID, goodPK := admittedInboundPeer(t, m, "198.51.100.9:4002")
	m.allowlist = nil

	var mu sync.Mutex
	var served []string
	m.SetACMEChallengeHook(func(_ string, key string, _ []byte, _ time.Time) {
		if strings.HasPrefix(key, "boom") {
			panic("injected handler failure with frame detail " + key)
		}
		mu.Lock()
		served = append(served, key)
		mu.Unlock()
	})
	expires := time.Now().Add(time.Minute).Unix()
	frame := func(key string) []byte {
		payload, err := Encode(MsgACMEChallenge, ACMEChallengePayload{Key: key, Value: []byte("v"), Expires: expires})
		if err != nil {
			t.Fatal(err)
		}
		return payload
	}

	if err := m.handlePeerMessage(context.Background(), bad, nil, badPK, frame("boom-secret-body")); err != nil {
		t.Fatalf("panicking frame returned %v, want it dropped with nil", err)
	}
	if m.hasPeerConnection(bad) {
		t.Fatal("the peer whose frame panicked is still connected")
	}
	if _, ok := m.admittedPeer(badID); ok {
		t.Fatal("the peer whose frame panicked is still admitted")
	}
	if err := m.handlePeerMessage(context.Background(), good, nil, goodPK, frame("fine")); err != nil {
		t.Fatalf("other peer frame: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), served...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "fine" {
		t.Fatalf("other peer served %v, want [fine]", got)
	}
	if !m.hasPeerConnection(good) {
		t.Fatal("the unrelated peer was disconnected")
	}
	if _, ok := m.admittedPeer(goodID); !ok {
		t.Fatal("the unrelated peer lost admission")
	}
	out := logs.String()
	if !strings.Contains(out, "mesh peer frame handler panicked") {
		t.Fatalf("no containment line logged: %s", out)
	}
	for _, leak := range []string{"boom-secret-body", "injected handler failure", "203.0.113.7"} {
		if strings.Contains(out, leak) {
			t.Fatalf("log leaks %q: %s", leak, out)
		}
	}
}

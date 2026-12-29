package gossip

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"golang.org/x/net/websocket"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/testlog"
)

// TestExchangeDialWrongIdentityImmediateDataIsNotIngestedOrDispatched runs the
// frame-wins interleaving deterministically: connectPeer has registered the
// exchange socket and started its receive loop, but establish has not yet
// checked the advertised identity when the first general data frame arrives.
func TestExchangeDialWrongIdentityImmediateDataIsNotIngestedOrDispatched(t *testing.T) {
	before := logaddr.Current()
	logaddr.SetMode(logaddr.Off)
	t.Cleanup(func() { logaddr.SetMode(before) })
	capture := testlog.Start(t)
	localWallet, localIdentity := newIdentity(t)
	localPK, err := pubKeyFromHex(localIdentity)
	if err != nil {
		t.Fatal(err)
	}
	remoteKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	expectedKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	expectedIdentity := fmt.Sprintf("%x", expectedKey.PubKey().Compressed())

	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var dispatched atomic.Int32
	m := NewManager(ManagerConfig{
		Wallet: localWallet,
		Logger: slog.Default(),
		Store:  store,
		OnEnvelope: func(*envelope.Envelope) {
			dispatched.Add(1)
		},
	})
	establishBlocked := make(chan *MeshPeer, 1)
	releaseEstablish := make(chan struct{})
	var releaseOnce sync.Once
	m.establishHook = func(mp *MeshPeer) {
		establishBlocked <- mp
		<-releaseEstablish
	}

	data := &envelope.Envelope{
		Type: "data", Topic: "test:identity", Payload: `{"value":1}`,
		Timestamp: time.Now().Unix(), TTL: 60,
	}
	data.Sign(remoteKey)
	raw, err := data.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := Encode(MsgData, json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}

	remoteReady := make(chan *auth.Peer, 1)
	remoteClosed := make(chan struct{})
	serverErr := make(chan error, 1)
	handler := websocket.Handler(func(conn *websocket.Conn) {
		transport := NewServerWSTransport(conn)
		remote := auth.NewPeer(&auth.PeerOptions{
			Wallet: wallet.NewTestWallet(t, remoteKey), Transport: transport,
		})
		if err := remote.Start(); err != nil {
			serverErr <- err
			return
		}
		defer remote.Stop()
		remoteReady <- remote
		transport.StartReceive()
		close(remoteClosed)
	})
	server := httptest.NewServer(handler)
	defer func() {
		releaseOnce.Do(func() { close(releaseEstablish) })
		m.Stop()
		server.Close()
	}()
	endpoint := "ws" + server.URL[len("http"):]
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	connectDone := make(chan error, 1)
	go func() {
		_, _, _, err := m.connectPeer(ctx, endpoint, connectPeerOptions{
			expectedIdentity: expectedIdentity,
			exchange:         true,
		})
		connectDone <- err
	}()

	var remote *auth.Peer
	select {
	case remote = <-remoteReady:
	case err := <-serverErr:
		t.Fatalf("remote peer start: %v", err)
	case <-ctx.Done():
		t.Fatal("remote peer did not start")
	}
	var mp *MeshPeer
	select {
	case mp = <-establishBlocked:
	case <-ctx.Done():
		t.Fatal("outbound establishment did not reach the identity check")
	}
	if mp.expectedIdentity != expectedIdentity || !mp.exchange {
		t.Fatalf("connection metadata = (%q, exchange=%v), want (%q, true)",
			mp.expectedIdentity, mp.exchange, expectedIdentity)
	}

	sendDone := make(chan error, 1)
	go func() {
		sendDone <- remote.ToPeer(ctx, payload, localPK, 5000)
	}()
	select {
	case <-remoteClosed:
	case <-ctx.Done():
		t.Fatal("wrong-identity frame did not close the connection")
	}
	m.mu.RLock()
	_, stillPresent := m.peers[mp.origKey]
	closeReason := mp.closeReason
	m.mu.RUnlock()
	if stillPresent || closeReason != "identity_mismatch" {
		t.Fatalf("peer present = %v, close reason = %q; want false, identity_mismatch", stillPresent, closeReason)
	}
	stored, err := store.QueryByTopic(data.Topic, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(stored); got != 0 {
		t.Fatalf("stored envelopes = %d, want 0", got)
	}
	if got := dispatched.Load(); got != 0 {
		t.Fatalf("dispatched envelopes = %d, want 0", got)
	}

	releaseOnce.Do(func() { close(releaseEstablish) })
	select {
	case connectErr := <-connectDone:
		if !errors.Is(connectErr, errIdentityMismatch) {
			t.Fatalf("connectPeer() error = %v, want %v", connectErr, errIdentityMismatch)
		}
	case <-ctx.Done():
		t.Fatal("connectPeer did not return after establishment resumed")
	}
	select {
	case <-sendDone:
	case <-ctx.Done():
		t.Fatal("remote data send did not return")
	}
	logs := capture.Finish().AnvilLog
	receivedPrefix := identityHex(remoteKey)[:16]
	if !strings.Contains(logs, "mesh peer identity did not match advertisement") ||
		strings.Contains(logs, "received=") || strings.Contains(logs, receivedPrefix) || strings.Contains(logs, endpoint) {
		t.Errorf("identity mismatch log missing or disclosed the received identity or endpoint: %s", logs)
	}

}

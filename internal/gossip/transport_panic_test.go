package gossip

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"golang.org/x/net/websocket"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

// A panic in the OnData callback on one connection's handshake frame is
// recovered in the read loop: that connection is closed with one fixed line,
// and a second connection on the same server keeps being served.
func TestTransportDispatchPanicClosesOnlyThatConnection(t *testing.T) {
	logs := &syncLogBuffer{}
	m := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWalletForRandomKey(t),
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	defer m.Stop()
	poison, _ := ec.NewPrivateKey()
	poisonHex := fmt.Sprintf("%x", poison.PubKey().Compressed())
	served := make(chan struct{}, 4)
	finished := make(chan struct{}, 4)
	ts := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		st := NewServerWSTransport(conn)
		st.MarkAuthorized()
		m.attachTransport(st)
		_ = st.OnData(func(_ context.Context, msg *auth.AuthMessage) error {
			if fmt.Sprintf("%x", msg.IdentityKey.Compressed()) == poisonHex {
				panic("injected handshake failure " + poisonHex)
			}
			served <- struct{}{}
			return nil
		})
		st.StartReceive()
		finished <- struct{}{}
	}))
	defer ts.Close()
	dial := func() *websocket.Conn {
		c, err := websocket.Dial("ws"+ts.URL[len("http"):], "", "http://localhost")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	bad, good := dial(), dial()
	frame := func(key *ec.PrivateKey) []byte {
		return []byte(fmt.Sprintf(`{"identityKey":"%x","messageType":"general"}`, key.PubKey().Compressed()))
	}
	if err := websocket.Message.Send(bad, frame(poison)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection whose handshake dispatch panicked was not closed")
	}
	other, _ := ec.NewPrivateKey()
	if err := websocket.Message.Send(good, frame(other)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("the other connection was not served after the panic")
	}
	select {
	case <-finished:
		t.Fatal("the other connection was closed")
	default:
	}
	out := logs.String()
	if !strings.Contains(out, "mesh auth frame handler panicked; connection closed") {
		t.Fatalf("no containment line logged: %s", out)
	}
	for _, leak := range []string{poisonHex, "injected handshake failure", "127.0.0.1"} {
		if strings.Contains(out, leak) {
			t.Fatalf("log leaks %q: %s", leak, out)
		}
	}
}

// A detach that itself panics inside the frame recover is logged, not swallowed.
func TestPeerFramePanicLogsDetachPanic(t *testing.T) {
	logaddr.SetMode(logaddr.Full)
	t.Cleanup(func() { logaddr.SetMode(logaddr.Off) })
	logs := &syncLogBuffer{}
	m := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWalletForRandomKey(t),
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	defer m.Stop()
	mp, _, pk := admittedInboundPeer(t, m, "203.0.113.8:4003")
	mp.closeFunc = func() error { panic("detach failure") }
	m.SetACMEChallengeHook(func(string, string, []byte, time.Time) { panic("handler failure") })
	payload, _ := Encode(MsgACMEChallenge, ACMEChallengePayload{Key: "k", Value: []byte("v"), Expires: time.Now().Add(time.Minute).Unix()})
	if err := m.handlePeerMessage(context.Background(), mp, nil, pk, payload); err != nil {
		t.Fatalf("handlePeerMessage = %v, want nil", err)
	}
	out := logs.String()
	for _, want := range []string{"mesh peer frame handler panicked", "mesh peer detach after handler panic also panicked"} {
		_, rest, found := strings.Cut(out, want)
		if !found {
			t.Fatalf("missing %q in log: %s", want, out)
		}
		fields, _, _ := strings.Cut(rest, "\n")
		if strings.Contains(fields, "203.0.113.8") || !strings.Contains(fields, "inbound=true") {
			t.Fatalf("unexpected peer diagnostics for %q: %s", want, fields)
		}
	}
	if strings.Contains(out, "detach failure") || strings.Contains(out, "handler failure") {
		t.Fatalf("log carries a panic value: %s", out)
	}
}

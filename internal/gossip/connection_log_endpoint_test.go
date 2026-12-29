package gossip

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

func TestConnectionHistoryFiltersPeerEndpoint(t *testing.T) {
	previous := logaddr.Current()
	t.Cleanup(func() { logaddr.SetMode(previous) })
	for _, mode := range []logaddr.Mode{logaddr.Off, logaddr.Prefix, logaddr.Full} {
		t.Run(mode.String(), func(t *testing.T) {
			logaddr.SetMode(mode)
			remoteWallet, _ := newIdentity(t)
			remote := NewManager(ManagerConfig{Wallet: remoteWallet})
			defer remote.Stop()
			server := httptest.NewServer(remote.MeshHandler())
			defer server.Close()

			host := server.Listener.Addr().String()
			endpoint := (&url.URL{
				Scheme: "ws", Host: host, User: url.UserPassword("fixture-user", "fixture-password"),
				Path: "/fixture-path", RawQuery: "key=fixture-query", Fragment: "fixture-fragment",
			}).String()
			journalPath := filepath.Join(t.TempDir(), "mesh", "connections.jsonl")
			journal, err := NewConnectionLog(journalPath, 10)
			if err != nil {
				t.Fatal(err)
			}
			localWallet, _ := newIdentity(t)
			local := NewManager(ManagerConfig{Wallet: localWallet, ConnectionLog: journal})
			defer local.Stop()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			peer, _, identity, err := local.connectPeer(ctx, endpoint, connectPeerOptions{})
			if err != nil {
				t.Fatalf("connect to loopback peer: %v", err)
			}
			if peer.Endpoint != endpoint {
				t.Fatalf("dialed peer endpoint = %q, want %q", peer.Endpoint, endpoint)
			}
			// The outbound handshake alone binds identity without writing an
			// identified event. Exercise that recorder with the live peer too.
			local.notePeerIdentity(identity)
			local.removeMeshPeerWithReason(peer, "fixture")

			want := map[logaddr.Mode]string{
				logaddr.Off: "", logaddr.Prefix: "127.0.0.0/24", logaddr.Full: host,
			}[mode]
			file, err := os.Open(journalPath)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			var events []ConnectionEvent
			decoder := json.NewDecoder(file)
			for {
				var event ConnectionEvent
				err := decoder.Decode(&event)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				events = append(events, event)
			}
			checkConnectionHistoryEndpoint(t, "journal", events, want)
			checkConnectionHistoryEndpoint(t, "operator status", local.RecentConnections(10), want)
			checkConnectionHistoryEndpoint(t, "public status", local.RecentPublicConnections(10), want)
		})
	}
}

func checkConnectionHistoryEndpoint(t *testing.T, surface string, events []ConnectionEvent, want string) {
	t.Helper()
	names := []string{"connected", "identified", "disconnected"}
	if len(events) != len(names) {
		t.Fatalf("%s: want %v, got %+v", surface, names, events)
	}
	for i, event := range events {
		if event.Event != names[i] || event.Direction != "outbound" || event.Endpoint != want {
			t.Errorf("%s event %d: want outbound %s with endpoint %q, got %+v", surface, i, names[i], want, event)
		}
	}
}

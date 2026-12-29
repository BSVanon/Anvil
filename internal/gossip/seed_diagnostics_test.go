package gossip

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

type seedLogWriter func([]byte)

func (write seedLogWriter) Write(p []byte) (int, error) {
	write(p)
	return len(p), nil
}

func TestSeedRefusalLogsOnlyModeFilteredHost(t *testing.T) {
	previous := logaddr.Current()
	t.Cleanup(func() { logaddr.SetMode(previous) })

	for _, event := range []struct {
		name    string
		message string
		allowed []string
	}{
		{"refusal", "seed peer refused by allowed_peers, backing off", []string{strangerHex}},
		{"disconnect", "seed peer disconnected, reconnecting", nil},
	} {
		t.Run(event.name, func(t *testing.T) {
			for _, mode := range []logaddr.Mode{logaddr.Off, logaddr.Prefix, logaddr.Full} {
				t.Run(mode.String(), func(t *testing.T) {
					logaddr.SetMode(mode)
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					remoteWallet, _ := newIdentity(t)
					remote := newAllowlistTestManager(t, "seed-diagnostics", remoteWallet, nil)
					conns := make(chan net.Conn, 1)
					server := httptest.NewUnstartedServer(remote.MeshHandler())
					if event.allowed == nil {
						server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
							if state == http.StateHijacked {
								conns <- conn
							}
						}
					}
					server.Start()
					t.Cleanup(server.Close)
					host := server.Listener.Addr().String()
					endpoint := websocketURL(server.URL) + "/seed-private-path?key=seed-private-query#seed-private-fragment"
					lines := make(chan string, 1)
					logger := slog.New(slog.NewTextHandler(seedLogWriter(func(p []byte) {
						line := string(p)
						if event.allowed == nil && strings.Contains(line, "seed peer connected") {
							// The upgrade has already handed its socket to the remote handler.
							select {
							case conn := <-conns:
								_ = conn.Close()
							case <-ctx.Done():
							}
						}
						if strings.Contains(line, event.message) {
							lines <- line
							cancel()
						}
					}), nil))
					localWallet, _ := newIdentity(t)
					local := NewManager(ManagerConfig{Wallet: localWallet, Logger: logger, AllowedPeers: event.allowed})
					defer local.Stop()
					local.ConnectSeedWithReconnect(ctx, endpoint, time.Minute)
					select {
					case line := <-lines:
						want := map[logaddr.Mode]string{
							logaddr.Off: `endpoint=""`, logaddr.Prefix: "endpoint=127.0.0.0/24", logaddr.Full: "endpoint=" + host,
						}[mode]
						if !strings.Contains(line, want+" ") || strings.Contains(line, "ws://") || strings.Contains(line, "seed-private-") {
							t.Fatalf("want %s and no URL details in seed diagnostic:\n%s", want, line)
						}
					default:
						t.Fatalf("seed did not log %q: %v", event.message, ctx.Err())
					}
				})
			}
		})
	}
}

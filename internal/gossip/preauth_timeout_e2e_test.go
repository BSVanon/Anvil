package gossip

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"golang.org/x/net/websocket"
)

type preAuthTestEndpoint struct {
	url         string
	dialAddress string
	tlsConfig   *tls.Config
}

func dialSilentPreAuthClient(t *testing.T, endpoint preAuthTestEndpoint) *websocket.Conn {
	t.Helper()
	config, err := websocket.NewConfig(endpoint.url, "https://client.test")
	if err != nil {
		t.Fatal(err)
	}
	config.TlsConfig = endpoint.tlsConfig
	dialer := netguard.TrustedDialer(netguard.Options{DialTimeout: 5 * time.Second})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := dialE2E(ctx, config, dialer, endpoint.dialAddress)
	if err != nil {
		t.Fatalf("silent WebSocket upgrade: %v", err)
	}
	return conn
}

func TestMeshEntryPointsExpirePreAuthSlotsAndKeepAuthorizedPeer(t *testing.T) {
	t.Parallel()
	for _, entryPoint := range []string{"plaintext", "gateway TLS"} {
		entryPoint := entryPoint
		t.Run(entryPoint, func(t *testing.T) {
			t.Parallel()
			walletA, identityA := newIdentity(t)
			walletB, identityB := newIdentity(t)
			receivedA := make(chan string, 1)
			receivedB := make(chan string, 1)
			managerA := newGatewayTLSMeshManager(t, walletA, []string{identityB}, receivedA)
			managerB := newGatewayTLSMeshManager(t, walletB, []string{identityA}, receivedB)

			var endpoint preAuthTestEndpoint
			if entryPoint == "plaintext" {
				server := httptest.NewServer(managerA.MeshHandler())
				t.Cleanup(server.Close)
				endpoint.url = "ws" + server.URL[len("http"):]
			} else {
				server := startGatewayMeshTLSServer(t, managerA.MeshHandler(), time.Second)
				endpoint = preAuthTestEndpoint{url: server.meshURL, dialAddress: server.dialAddress, tlsConfig: server.tlsConfig}
			}

			clients := make([]*websocket.Conn, 0, maxUnauthenticatedConns)
			for i := 0; i < maxUnauthenticatedConns; i++ {
				client := dialSilentPreAuthClient(t, endpoint)
				clients = append(clients, client)
				t.Cleanup(func() { _ = client.Close() })
			}
			if got := managerA.unauthConns.Load(); got != maxUnauthenticatedConns {
				t.Fatalf("pre-auth reservations = %d, want %d", got, maxUnauthenticatedConns)
			}
			if extra := dialSilentPreAuthClientExpectRefusal(t, endpoint); extra == nil {
				t.Fatal("upgrade beyond the pre-auth limit succeeded")
			}

			closed := make(chan error, len(clients))
			for _, client := range clients {
				client := client
				go func() {
					var raw []byte
					closed <- websocket.Message.Receive(client, &raw)
				}()
			}
			deadline := time.NewTimer(preAuthHandshakeTimeout + 3*time.Second)
			defer deadline.Stop()
			for range clients {
				select {
				case err := <-closed:
					if err == nil {
						t.Fatal("silent pre-auth connection received a frame instead of closing")
					}
				case <-deadline.C:
					t.Fatalf("silent pre-auth connections remained open past %s", preAuthHandshakeTimeout)
				}
			}
			<-time.After(100 * time.Millisecond)
			if got := managerA.unauthConns.Load(); got != 0 {
				t.Fatalf("expired connections retained %d pre-auth reservations", got)
			}

			opts := connectPeerOptions{tlsConfig: endpoint.tlsConfig, dialAddress: endpoint.dialAddress}
			if _, _, _, err := managerB.connectPeer(t.Context(), endpoint.url, opts); err != nil {
				t.Fatalf("legitimate peer after pre-auth expiry: %v", err)
			}
			<-time.After(preAuthHandshakeTimeout + 250*time.Millisecond)
			if managerA.PeerCount() != 1 || managerB.PeerCount() != 1 {
				t.Fatalf("authorized peer counts after pre-auth bound = %d/%d, want 1/1", managerA.PeerCount(), managerB.PeerCount())
			}
			managerB.BroadcastEnvelope(gatewayMeshEnvelope(t, "oracle:preauth:b-to-a"))
			awaitGatewayMeshTopic(t, receivedA, "oracle:preauth:b-to-a")
			managerA.BroadcastEnvelope(gatewayMeshEnvelope(t, "oracle:preauth:a-to-b"))
			awaitGatewayMeshTopic(t, receivedB, "oracle:preauth:a-to-b")
		})
	}
}

func dialSilentPreAuthClientExpectRefusal(t *testing.T, endpoint preAuthTestEndpoint) error {
	t.Helper()
	config, err := websocket.NewConfig(endpoint.url, "https://client.test")
	if err != nil {
		return err
	}
	config.TlsConfig = endpoint.tlsConfig
	dialer := netguard.TrustedDialer(netguard.Options{DialTimeout: 5 * time.Second})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := dialE2E(ctx, config, dialer, endpoint.dialAddress)
	if conn != nil {
		_ = conn.Close()
		return nil
	}
	if err == nil {
		return fmt.Errorf("upgrade was unexpectedly accepted")
	}
	return err
}

// dialE2E dials through netguard's WebSocket dial, or connects dialAddress
// while keeping config.Location for SNI and Host when a test sets one.
func dialE2E(ctx context.Context, config *websocket.Config, dialer *netguard.Dialer, dialAddress string) (*websocket.Conn, error) {
	if dialAddress == "" {
		return dialer.DialWebsocket(ctx, config)
	}
	return dialWebsocketAt(ctx, config, dialer, dialAddress)
}

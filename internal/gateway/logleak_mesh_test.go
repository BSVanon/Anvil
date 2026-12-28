package gateway

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/testlog"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func logLeakMeshUpgrade(t *testing.T) {
	for _, variant := range []string{"success", "helper error"} {
		t.Run(variant, func(t *testing.T) {
			s := testlog.For("GT-11/mesh/" + variant)
			capture := testlog.Start(t)
			key, err := ec.NewPrivateKey()
			require.NoError(t, err)
			nodeWallet, err := wallet.NewCompletedProtoWallet(key)
			require.NoError(t, err)
			manager := gossip.NewManager(gossip.ManagerConfig{Wallet: nodeWallet, IdentityKey: key})
			defer manager.Stop()
			real := manager.MeshHandler()
			var calls atomic.Int32
			finished := make(chan struct{}, 1)
			router := &Router{API: http.NotFoundHandler(), APIIPs: NewAPIIPSet([]string{"127.0.0.1"}),
				Mesh: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					defer func() { finished <- struct{}{} }()
					real.ServeHTTP(w, r)
				})}
			server := httptest.NewUnstartedServer(router)
			server.Config.ErrorLog = capture.ErrorLog()
			server.StartTLS()
			defer server.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/mesh?probe="+s.Query, nil)
			require.NoError(t, err)
			req.Header.Set("Referer", "https://client.example/"+s.Referer)
			req.Header.Set("Origin", "https://client.example")
			if variant == "success" {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
				req.Header.Set("Sec-WebSocket-Version", "13")
				req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("the sample nonce"))) // RFC 6455 section 1.3 sample
			}
			client := server.Client()
			client.Timeout = 3 * time.Second
			response, err := client.Do(req)
			require.NoError(t, err)
			defer response.Body.Close()
			var body []byte
			if variant == "success" {
				require.Equal(t, http.StatusSwitchingProtocols, response.StatusCode)
				require.Equal(t, "websocket", strings.ToLower(response.Header.Get("Upgrade")))
				require.Equal(t, "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=", response.Header.Get("Sec-WebSocket-Accept"))
			} else {
				require.Equal(t, http.StatusBadRequest, response.StatusCode)
				body, err = io.ReadAll(response.Body)
				require.NoError(t, err)
				require.Equal(t, "not websocket protocol", string(body))
			}
			require.NoError(t, response.Body.Close())
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("mesh handler did not return")
			}
			require.EqualValues(t, 1, calls.Load(), "real mesh handler visits")
			manager.Stop()
			out := capture.Finish()
			if variant == "success" {
				require.Contains(t, out.Log, "mesh peer accepted (inbound)")
			}
			testlog.RequireResponseJSON(t, response.StatusCode, response.Header, body)
			found := append(s.InOutput(out), s.InHeaders(response.Header)...)
			testlog.Check(t, append(found, s.Find("body", string(body))...))
		})
	}
}

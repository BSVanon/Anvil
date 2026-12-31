package gateway

import (
	"crypto/rand"
	"crypto/sha1"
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

func logLeakMeshUpgrade(t *testing.T, checks *testlog.ProbeChecks) {
	for _, variant := range []string{"success", "helper error"} {
		checks.Run(t, variant, variant != "success", func(t *testing.T) {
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
			req.Header.Set("Origin", "https://"+s.Form+".example.org")
			var accept string
			fixed := map[testlog.RequestValue]string{
				{Surface: "header", Name: "connection", Value: "Upgrade"}:       "selects an HTTP upgrade",
				{Surface: "header", Name: "upgrade", Value: "websocket"}:        "selects WebSocket",
				{Surface: "header", Name: "sec-websocket-version", Value: "13"}: "requests RFC 6455",
			}
			if variant == "success" {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
				req.Header.Set("Sec-WebSocket-Version", "13")
				nonce := make([]byte, 16)
				_, err := rand.Read(nonce)
				require.NoError(t, err)
				wireKey := base64.StdEncoding.EncodeToString(nonce)
				s.RegisterExact("WebSocket client key", wireKey)
				req.Header.Set("Sec-WebSocket-Key", wireKey)
				// RFC 6455 §4.2.2 defines the accept value for this key.
				digest := sha1.Sum([]byte(wireKey + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
				accept = base64.StdEncoding.EncodeToString(digest[:])
				s.RegisterExact("WebSocket accept", accept)
			}
			testlog.AuditRequest(t, req, "/mesh", s, fixed)
			client := server.Client()
			client.Timeout = 3 * time.Second
			response, err := client.Do(req)
			require.NoError(t, err)
			defer response.Body.Close()
			var body []byte
			if variant == "success" {
				require.Equal(t, http.StatusSwitchingProtocols, response.StatusCode)
				require.Equal(t, "websocket", strings.ToLower(response.Header.Get("Upgrade")))
				require.Equal(t, []string{accept}, response.Header.Values("Sec-WebSocket-Accept"))
				response.Header.Del("Sec-WebSocket-Accept")
				checks.Reached(t, int(calls.Load()))
			} else {
				require.Equal(t, http.StatusBadRequest, response.StatusCode)
				body, err = io.ReadAll(response.Body)
				require.NoError(t, err)
				require.Equal(t, "not websocket protocol", string(body))
				testlog.RequireRefusalHeaders(t, http.Header{}, response.Header, nil, string(body))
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

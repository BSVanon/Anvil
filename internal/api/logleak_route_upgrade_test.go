package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestLogLeakGT12PublicSidecarUpgrade(t *testing.T) {
	for _, variant := range []string{"success", "helper error"} {
		t.Run(variant, func(t *testing.T) {
			id := "GT-12/public upgrade/" + variant
			s := testlog.For(id)
			capture := testlog.Start(t)
			var calls atomic.Int32
			worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/"+s.Path || r.URL.Query().Get("probe") != s.Query {
					t.Error("upstream did not receive the upgrade target")
				}
				headers := http.Header{"X-Worker-Private": {s.Upstream}}
				if variant == "helper error" {
					w.Header().Set("X-Worker-Private", s.Upstream)
					http.Error(w, s.Upstream, http.StatusBadGateway)
					return
				}
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(w, r, headers)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if err := conn.WriteMessage(websocket.TextMessage, []byte("fixture frame")); err != nil {
					t.Error(err)
				}
			})
			registry, _ := runSidecarRegistry(t, worker.URL, func(entry *sidecar.Entry) {
				entry.Name = s.Form
				entry.Auth = "none"
				configureSidecarStream(t, entry, `"websocket":true`)
			})
			srv := testServer(t)
			defer srv.Close()
			srv.SetSidecars(registry)
			node := httptest.NewUnstartedServer(srv.Handler())
			node.Config.ErrorLog = capture.ErrorLog()
			node.Start()
			defer node.Close()
			dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
			target := "ws" + strings.TrimPrefix(node.URL, "http") + "/svc/" + s.Form + "/" + s.Path + "?probe=" + s.Query
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
			req.Header.Set("Referer", "https://client.example/"+s.Referer)
			auditLogLeakRequest(t, req, &s)
			conn, response, err := dialer.DialContext(req.Context(), target, req.Header)
			var body string
			require.NotNil(t, response)
			if response.Body != nil {
				data, readErr := io.ReadAll(response.Body)
				response.Body.Close()
				require.NoError(t, readErr)
				body = string(data)
			}
			if variant == "success" {
				require.NoError(t, err)
				defer conn.Close()
				require.Equal(t, http.StatusSwitchingProtocols, response.StatusCode)
				require.Equal(t, "websocket", strings.ToLower(response.Header.Get("Upgrade")))
				require.NotEmpty(t, response.Header.Get("Sec-WebSocket-Accept"))
				require.Empty(t, body)
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
				kind, frame, err := conn.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, websocket.TextMessage, kind)
				require.Equal(t, "fixture frame", string(frame))
				require.NoError(t, conn.Close())
			} else {
				require.ErrorIs(t, err, websocket.ErrBadHandshake)
				failure := sidecar.Unavailable(http.StatusBadGateway)
				logLeakCodedError(failure.Status, failure.Code, failure.Description).withHeaders(logLeakCORSHeaders("GET, POST, OPTIONS", corsAllowedHeaders, corsExposedHeaders), "Content-Length", "Date").check(t, response.StatusCode, response.Header, body, s)
			}
			require.EqualValues(t, 1, calls.Load())
			node.Close()
			found := append(s.InHeaders(response.Header), s.Find("body", body)...)
			checkLogLeak(t, id, append(found, s.InOutput(capture.Finish())...))
		})
	}
}

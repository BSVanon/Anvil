package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

type logLeakStreamRecorder struct {
	*httptest.ResponseRecorder
	afterFlush func()
}

func (w *logLeakStreamRecorder) Flush() {
	w.ResponseRecorder.Flush()
	if w.afterFlush != nil {
		w.afterFlush()
	}
}

func logLeakMessageSubscribe(t *testing.T, checks *logLeakProbeChecks) {
	for _, variant := range []string{"success", "failure"} {
		checks.runStep(t, variant, variant != "success", func(t *testing.T) {
			id := "GT-7/GET /messages/subscribe/" + variant
			s := testlog.For(id)
			capture := testlog.Start(t)
			srv, node := buildTestServerBRC31(t, nil)
			_, owner, _ := newKeyWallet(t)
			srv.sseHeartbeat = 5 * time.Millisecond
			if variant == "success" {
				srv.msgSessions.m[s.Query] = sessionEntry{identityHex: owner, expiry: time.Now().Add(time.Minute)}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/messages/subscribe?token="+s.Query+"&messageBox="+s.Form, nil)
			setLogLeakHeaders(req, s)
			req.Header.Set("Last-Event-ID", s.Path)
			w := &logLeakStreamRecorder{ResponseRecorder: httptest.NewRecorder()}
			msg := &messaging.StoredMessage{Message: messaging.Message{
				MessageID: "fixture", Sender: owner, Recipient: owner, MessageBox: s.Form, Body: s.Body, Timestamp: 1,
			}, AttestedBy: "local"}
			decoy := &messaging.StoredMessage{Message: messaging.Message{
				MessageID: "out-of-scope-event", Sender: node, Recipient: node, MessageBox: s.Form, Body: s.Body, Timestamp: 1,
			}, AttestedBy: "local"}
			calls := 0
			published := false
			w.afterFlush = func() {
				if strings.Contains(w.Body.String(), "\nid: 1\n") {
					cancel()
					return
				}
				srv.msgHub.mu.RLock()
				n := len(srv.msgHub.subs[messageSubKey(owner, s.Form)])
				nodeSubs := len(srv.msgHub.subs[messageSubKey(node, s.Form)])
				srv.msgHub.mu.RUnlock()
				if !published && n+nodeSubs > 0 {
					published = true
					calls = n
					srv.msgHub.notifyStored(decoy)
					srv.msgHub.notifyStored(msg)
				}
			}

			auditLogLeakRequest(t, req, &s)
			srv.Handler().ServeHTTP(w, req)
			if variant == "failure" {
				logLeakPublicError(401, "unauthorized: session token (POST /messages/session) or operator token required").
					withHeaders(brc31Headers.header(false)).check(t, w.Code, w.Result().Header, w.Body.String(), s)
				require.Zero(t, calls)
				checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, w.ResponseRecorder, nil))
				return
			}
			require.NotContains(t, w.Body.String(), decoy.MessageID)
			require.Equal(t, 1, calls, "real inbox subscriptions")
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "no-cache", w.Result().Header.Get("Cache-Control"))
			require.Equal(t, "keep-alive", w.Result().Header.Get("Connection"))
			require.Equal(t, "*", w.Result().Header.Get("Access-Control-Allow-Origin"))
			require.Equal(t, "no", w.Result().Header.Get("X-Accel-Buffering"))
			raw, err := json.Marshal(msg)
			require.NoError(t, err)
			want := fmt.Sprintf(": reconnected — use POST /listMessages to backfill\n\nid: 1\ndata: %s\n\n", raw)
			require.Equal(t, want, strings.ReplaceAll(w.Body.String(), ": ping\n\n", ""))
			body := strings.Replace(w.Body.String(), string(raw), "", 1)
			found := append(s.InOutput(capture.Finish()), s.InHeaders(w.Result().Header)...)
			checkLogLeak(t, id, append(found, s.Find("stream body", body)...))
			checks.success(t, w.Result().Header, calls)
		})
	}
}

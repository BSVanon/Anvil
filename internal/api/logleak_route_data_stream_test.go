package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func TestSSEReconnectCommentBothStreams(t *testing.T) {
	srv := testServerWithMsgStore(t)
	t.Cleanup(srv.Close)
	for _, stream := range []struct{ target, hint string }{
		{"/data/subscribe?topic=fixture", "events between disconnect and reconnect may be lost; use GET /data?since=TIMESTAMP to backfill"},
		{"/messages/subscribe?messageBox=fixture", "use POST /listMessages to backfill"},
	} {
		for _, tc := range []struct{ name, header, id string }{
			{"absent", "", ""},
			{"decimal", "17239", " after id 17239"},
			{"noncanonical-decimal", "+017239", " after id 17239"},
			{"overflow", "9223372036854775808", ""},
			{"nonnumeric", "reconnect-sentinel", ""},
			{"carriage-return", "reconnect-sentinel\rdata: injected", ""},
		} {
			t.Run(stream.target+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, stream.target, nil)
				req.Header.Set("X-Anvil-Auth", srv.authToken)
				req.Header.Set("Last-Event-ID", tc.header)
				w := &logLeakStreamRecorder{ResponseRecorder: httptest.NewRecorder(), afterFlush: cancel}
				srv.Handler().ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)
				want := ""
				if tc.header != "" {
					want = fmt.Sprintf(": reconnected%s — %s\n\n", tc.id, stream.hint)
				}
				require.Equal(t, want, w.Body.String())
			})
		}
	}
}

func logLeakDataSubscribe(t *testing.T, checks *logLeakProbeChecks) {
	for _, variant := range []string{"success", "refusal"} {
		checks.runStep(t, variant, variant == "refusal", func(t *testing.T) {
			id := "GT-7/GET /data/subscribe/" + variant
			s := testlog.For(id)
			capture := testlog.Start(t)
			srv := testServer(t)
			t.Cleanup(srv.Close)
			srv.authToken = s.Form
			target := "/data/subscribe?probe=" + s.Query
			if variant == "success" {
				target += "&topic=" + s.Path
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			setLogLeakHeaders(req, s)
			req.Header.Set("X-Anvil-Auth", s.Form)
			req.Header.Set("Last-Event-ID", s.Body)
			auditLogLeakRequest(t, req, &s)
			const seq = 18437
			srv.sseHub.seqID.Store(seq - 1)
			s.RegisterExact("stream event id", strconv.Itoa(seq))
			msg := &envelope.Envelope{Type: "data", Topic: s.Path, Private: true}
			logLeakFreshWrite(func(fresh string) {
				s.RegisterExact("fresh stream payload", fresh)
				msg.Payload = fmt.Sprintf(`{"value":%q}`, fresh)
			}).beforeRequest()
			visits := 0
			srv.sseHub.onSubscribe = func(topic string) {
				require.Equal(t, msg.Topic, topic)
				visits++
				srv.sseHub.notify(&envelope.Envelope{Topic: s.Upstream, Payload: s.Upstream})
				srv.sseHub.notify(msg)
			}
			w := &logLeakStreamRecorder{ResponseRecorder: httptest.NewRecorder()}
			w.afterFlush = func() {
				if strings.Contains(w.Body.String(), "\ndata: ") {
					cancel()
				}
			}
			srv.Handler().ServeHTTP(w, req)
			if variant == "refusal" {
				checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, w.ResponseRecorder, nil))
				logLeakJSONContract(http.StatusBadRequest, logLeakErrorJSON("topic query parameter required")).
					withHeaders(privateCORSHeaders.header(false)).check(t, w.Code, w.Result().Header, w.Body.String(), s)
				require.Zero(t, visits)
				return
			}
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
			require.Equal(t, "keep-alive", w.Result().Header.Get("Connection"))
			raw, err := json.Marshal(msg)
			require.NoError(t, err)
			const comment = ": reconnected — events between disconnect and reconnect may be lost; use GET /data?since=TIMESTAMP to backfill\n\n"
			frame := fmt.Sprintf("id: %d\ndata: %s\n\n", seq, raw)
			require.Equal(t, comment+frame, w.Body.String())
			found := append(s.InOutput(capture.Finish()), s.InHeaders(w.Result().Header)...)
			checkLogLeak(t, id, append(found, s.Find("stream comment", strings.TrimSuffix(w.Body.String(), frame))...))
			require.Equal(t, 1, visits)
			checks.success(t, w.Result().Header, visits)
		})
	}
}

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/BSVanon/Anvil/internal/sitewatch"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

type logLeakScopeReporter struct {
	t      *testing.T
	domain string
	calls  int
	err    error
}

func logLeakAdminWatchStatus(t *testing.T, checks *logLeakProbeChecks) {
	for _, authenticated := range []bool{true, false} {
		variant := fmt.Sprintf("authenticated=%t", authenticated)
		checks.runStep(t, variant, !authenticated, func(t *testing.T) {
			id := checks.pattern + "/" + variant
			s := testlog.For(id)
			capture := testlog.Start(t)
			srv := NewServer(ServerConfig{AuthToken: s.Form})
			defer srv.Close()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/watch?probe="+s.Query, nil)
			setLogLeakHeaders(req, s)
			if authenticated {
				req.Header.Set("Authorization", "Bearer "+s.Form)
			}
			auditLogLeakRequest(t, req, &s)
			response := httptest.NewRecorder()
			srv.Handler().ServeHTTP(response, req)
			if authenticated {
				require.Equal(t, http.StatusOK, response.Code)
				requireLogLeakJSONEq(t, `{"sites":[]}`, response.Body.String())
				checks.success(t, response.Result().Header, 1)
			} else {
				require.Equal(t, http.StatusUnauthorized, response.Code)
			}
			checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, response, nil))
		})
	}
}

type logLeakWatchWriter struct {
	AdminWatch
	err error
}

func (w logLeakWatchWriter) Ack(_, _ string) (sitewatch.AckResult, error) {
	return sitewatch.AckResult{Acked: true, Durable: true}, w.err
}

func logLeakAdminWatchAck(t *testing.T, checks *logLeakProbeChecks) {
	for _, tc := range []struct {
		variant, code string
		status        int
		err           error
	}{
		{"success", "", 200, nil},
		{"unknown", "ERR_WATCH_UNKNOWN", 404, sitewatch.ErrWatchUnknown},
		{"stale", "ERR_WATCH_ACK_STALE", 409, sitewatch.ErrWatchAckStale},
		{"invalid", "ERR_WATCH_ACK_INVALID", 400, nil},
		{"store failure", "ERR_WATCH_STATE", 500, sitewatch.ErrWatchState},
		{"other failure", "ERR_WATCH_STATE", 500, errors.New("other failure")},
	} {
		checks.runStep(t, tc.variant, tc.status != http.StatusOK, func(t *testing.T) {
			id := checks.pattern + "/" + tc.variant
			s := testlog.For(id)
			capture := testlog.Start(t)
			name, outpoint := s.Body+".example", s.TxID+"_0"
			s.RegisterExact("watch_name", name)
			s.RegisterExact("watch_outpoint", outpoint)
			writer := logLeakWatchWriter{}
			if tc.err != nil {
				writer.err = fmt.Errorf("%w: %s %s", tc.err, name, outpoint)
			}
			srv := NewServer(ServerConfig{AuthToken: s.Form, Admin: AdminConfig{
				Watch: func() AdminWatch { return writer },
			}})
			defer srv.Close()
			body := fmt.Sprintf(`{"name":%q,"outpoint":%q}`, name, outpoint)
			if tc.variant == "invalid" {
				body = body[:len(body)-1] + fmt.Sprintf(`,%q:%q}`, s.Body, s.Body)
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/admin/watch/ack?probe="+s.Query, strings.NewReader(body))
			setLogLeakHeaders(req, s)
			req.Header.Set("Authorization", "Bearer "+s.Form)
			auditLogLeakRequest(t, req, &s)
			response := httptest.NewRecorder()
			srv.Handler().ServeHTTP(response, req)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			if tc.code != "" {
				require.Contains(t, response.Body.String(), `"code":"`+tc.code+`"`)
				if tc.status == http.StatusInternalServerError {
					requireLogLeakJSONEq(t, `{"status":"error","code":"ERR_WATCH_STATE","description":"","error":""}`, response.Body.String())
				}
			} else {
				requireLogLeakJSONEq(t, `{"acked":true,"durable":true}`, response.Body.String())
				checks.success(t, response.Result().Header, 1)
			}
			checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, response, nil))
		})
	}
}

func (r *logLeakScopeReporter) ScopeReport(_ context.Context, entry sitesfile.Entry, _ time.Duration) (gateway.ScopeReport, error) {
	r.calls++
	require.Equal(r.t, r.domain, entry.Value)
	report := testSiteScopeReport()
	report.Entry = r.domain
	return report, r.err
}

func logLeakSiteScopePath(t *testing.T, server *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	server.authToken = s.Form
	reporter := &logLeakScopeReporter{t: t, domain: s.Path + ".example.org"}
	server.SetGatewayScopeReporter(reporter)
	tc := logLeakPathCase{target: "/admin/sites/" + reporter.domain + "/scope?limit=1&probe=" + s.Query,
		headers: http.Header{"Authorization": {"Bearer " + s.Form}}, status: 200, calls: 1}
	if variant == "helper error" {
		reporter.err = errors.New(s.Upstream)
		tc.status = 502
		tc.wantJSON = `{"status":"error","code":"site_unavailable","description":"Site scope is unavailable.","error":"Site scope is unavailable."}`
	} else {
		tc.check = func(t *testing.T, w *httptest.ResponseRecorder) {
			var answer adminSiteScopeResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
			require.Equal(t, reporter.domain, answer.Entry)
			require.Equal(t, "complete", answer.Scope.State)
			require.Len(t, answer.Scope.Outpoints, 1)
			require.Equal(t, answer.Scope.Outpoints[0], answer.Scope.Next)
		}
	}
	return tc, &reporter.calls
}

func logLeakAdminAlerts(t *testing.T, checks *logLeakProbeChecks) {
	for _, variant := range []string{"success", "helper error"} {
		checks.runStep(t, variant, variant != "success", func(t *testing.T) {
			id := "GT-7/POST /admin/alerts/test/" + variant
			s := testlog.For(id)
			capture := testlog.Start(t)
			// The default branch would also dispatch to ping.
			fixture := newAlertProbeRig(t, "webhook", "ping")
			want := `{"results":[{"target":"webhook","sent":true}]}`
			if variant == "helper error" {
				fixture.results["webhook"] = "timeout"
				want = `{"results":[{"target":"webhook","sent":false,"error":"timeout"}]}`
			}
			fixture.srv.authToken = s.Form
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/admin/alerts/test?probe="+s.Query, strings.NewReader(`{"targets":["webhook"]}`))
			setLogLeakHeaders(req, s)
			req.Header.Set("Authorization", "Bearer "+s.Form)
			auditLogLeakRequest(t, req, &s)
			response := httptest.NewRecorder()
			fixture.srv.Handler().ServeHTTP(response, req)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Equal(t, "webhook", fixture.called())
			require.Equal(t, "application/json", response.Header().Get("Content-Type"))
			requireLogLeakJSONEq(t, want, response.Body.String())
			checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, response, nil))
			if variant == "success" {
				checks.success(t, response.Result().Header, 1)
			}
		})
	}
}

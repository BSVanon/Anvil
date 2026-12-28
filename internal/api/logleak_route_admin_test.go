package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

type logLeakScopeReporter struct {
	t      *testing.T
	domain string
	calls  int
	err    error
}

func (r *logLeakScopeReporter) ScopeReport(_ context.Context, entry sitesfile.Entry, _ time.Duration) (gateway.ScopeReport, error) {
	r.calls++
	require.Equal(r.t, r.domain, entry.Value)
	report := testSiteScopeReport()
	report.Entry = r.domain
	return report, r.err
}

func logLeakSiteScopePath(t *testing.T, server *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	reporter := &logLeakScopeReporter{t: t, domain: s.Path + ".example.org"}
	server.SetGatewayScopeReporter(reporter)
	tc := logLeakPathCase{target: "/admin/sites/" + reporter.domain + "/scope?limit=1",
		headers: http.Header{"Authorization": {"Bearer test-token"}}, status: 200, calls: 1}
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

func logLeakAdminAlerts(t *testing.T, record func(int)) {
	for _, variant := range []string{"success", "helper error"} {
		t.Run(variant, func(t *testing.T) {
			id := "GT-7/POST /admin/alerts/test/" + variant
			s := testlog.For(id)
			capture := testlog.Start(t)
			fixture := newAlertProbeRig(t, "webhook")
			want := `{"results":[{"target":"webhook","sent":true}]}`
			if variant == "helper error" {
				fixture.results["webhook"] = "timeout"
				want = `{"results":[{"target":"webhook","sent":false,"error":"timeout"}]}`
			}
			spec := `{"targets":["webhook"]}`
			response := tokenAdminRequest(fixture.srv, http.MethodPost, "/admin/alerts/test?probe="+s.Query, "token", spec)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Equal(t, "webhook", fixture.called())
			if variant == "success" {
				record(1)
			}
			require.Equal(t, "application/json", response.Header().Get("Content-Type"))
			requireLogLeakJSONEq(t, want, response.Body.String())
			checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, response, nil))
		})
	}
}

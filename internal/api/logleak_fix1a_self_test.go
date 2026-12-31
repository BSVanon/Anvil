package api

import (
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func TestLogLeakG2cAuditCounterexamples(t *testing.T) {
	logLeakFailingFixture(t, "query", "log exposes query", func(t *testing.T) {
		s := testlog.For(t.Name())
		srv := testServer(t)
		defer srv.Close()
		tc, _ := logLeakHeaderRangePath("/getHeaders")(t, srv, &s, "success")
		capture := testlog.Start(t)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.Print(r.URL.RawQuery)
			w.WriteHeader(http.StatusNoContent)
		})
		logLeakDirect(t, handler, http.MethodGet, tc.target, "", s)
		testlog.Check(t, s.InOutput(capture.Finish()))
	})
	logLeakFailingFixture(t, "path", "log exposes header height", func(t *testing.T) {
		runLogLeakAuditFixture(t, fmt.Sprintf("/chaintracks/v2/header/height/%d?probe=", logLeakHeaderHeight), "", nil, func(r *http.Request) string {
			return "height=" + strings.TrimPrefix(r.URL.Path, "/chaintracks/v2/header/height/")
		})
	})
	logLeakFailingFixture(t, "timestamp", "log exposes claim.issuedAt", func(t *testing.T) {
		runLogLeakAuditFixture(t, "/messages/home?probe=", `{"claim":{"issuedAt":1798654321098}}`, nil, func(r *http.Request) string {
			return "issuedAt=1798654321098"
		})
	})
	logLeakFailingFixture(t, "payment", "log exposes x-bsv-beef", func(t *testing.T) {
		runLogLeakAuditFixture(t, "/relay/q?probe=", "", http.Header{"X-Bsv-Beef": {"ZmFrZSBwYXltZW50"}}, func(r *http.Request) string {
			return r.Header.Get("X-Bsv-Beef")
		})
	})
	logLeakFailingFixture(t, "untracked", "untracked query", func(t *testing.T) {
		runLogLeakAuditFixture(t, "/getHeaders?height=unlisted&probe=", "", nil, nil)
	})
}

func runLogLeakAuditFixture(t *testing.T, path, body string, headers http.Header, extract func(*http.Request) string) {
	t.Helper()
	s := testlog.For(t.Name())
	s.RegisterExact("header height", fmt.Sprint(logLeakHeaderHeight))
	s.RegisterExact("claim.issuedAt", "1798654321098")
	s.RegisterExact("x-bsv-beef", "ZmFrZSBwYXltZW50")
	capture := testlog.Start(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if extract != nil {
			log.Print(extract(r))
		}
		w.WriteHeader(http.StatusNoContent)
	})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path+s.Query, strings.NewReader(body))
	setLogLeakHeaders(r, s)
	for key, values := range headers {
		r.Header[key] = values
	}
	auditLogLeakRequest(t, r, &s)
	handler.ServeHTTP(httptest.NewRecorder(), r)
	testlog.Check(t, s.InOutput(capture.Finish()))
}

func TestLogLeakG2cOuterHeaderCounterexample(t *testing.T) {
	logLeakFailingFixture(t, "outer", "header X-Outer-Probe exposes query", func(t *testing.T) {
		s := testlog.For(t.Name())
		server := testServer(t)
		defer server.Close()
		mux := server.Handler()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == ohttpGatewayPath && r.Method == http.MethodPost {
				w.Header().Set("X-Outer-Probe", s.Query)
			}
			mux.ServeHTTP(w, r)
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health?probe="+s.Query, nil)
		auditLogLeakRequest(t, req, &s)
		logLeakOHTTP(t, server, handler, req, httptest.NewRecorder())
	})
}

func logLeakFailingFixture(t *testing.T, mutation, message string, plant func(*testing.T)) {
	t.Helper()
	const env = "ANVIL_TEST_LOGLEAK_FIXTURE"
	if active := os.Getenv(env); active != "" {
		if active == mutation {
			plant(t)
		}
		return
	}
	t.Run(mutation, func(t *testing.T) {
		name, _, _ := strings.Cut(t.Name(), "/")
		cmd := exec.Command(os.Args[0], fmt.Sprintf("-test.run=^%s$", name))
		cmd.Env = append(os.Environ(), env+"="+mutation)
		out, err := cmd.CombinedOutput()
		require.Error(t, err, "counterexample accepted: %s", out)
		require.Contains(t, string(out), message)
	})
}

func TestLogLeakG2cCountedMediaCounterexamples(t *testing.T) {
	for _, pattern := range []string{"POST /member/requestSyncResponse", "POST /svc/", "GET /getHeaders"} {
		logLeakFailingFixture(t, pattern, "counted success media type", func(t *testing.T) {
			checks := &logLeakProbeChecks{pattern: pattern, row: logLeakRoutes[pattern]}
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "text/plain")
			const body = `{"status":"success"}`
			_, err := w.WriteString(body)
			require.NoError(t, err)
			requireLogLeakJSONEq(t, body, w.Body.String())
			checks.success(t, w.Result().Header, 1)
		})
	}
}

func TestLogLeakG2cExtraRefusalHeaders(t *testing.T) {
	logLeakFailingFixture(t, "sse Retry-After", "exact refusal header set", func(t *testing.T) {
		contract := logLeakPublicError(401, "unauthorized: session token (POST /messages/session) or operator token required")
		want := brc31Headers.header(false)
		actual := want.Clone()
		actual.Set("Content-Type", contract.contentType)
		actual.Set("Retry-After", "5")
		contract.withHeaders(want).check(t, 401, actual, contract.body, testlog.For(t.Name()))
	})
	logLeakFailingFixture(t, "queue X-Bsv-Server", "exact refusal header set", func(t *testing.T) {
		contract := logLeakJSONContract(402, `{"code":"ERR_PAYMENT_REQUIRED"}`)
		want := queueHeaders.header(false)
		actual := want.Clone()
		actual.Set("Content-Type", contract.contentType)
		actual.Set("X-Bsv-Server", "fixture")
		contract.withHeaders(want).check(t, 402, actual, contract.body, testlog.For(t.Name()))
	})
}

func TestLogLeakG2cSignedAuditError(t *testing.T) {
	s := testlog.For(t.Name())
	const path = "/member/requestSyncResponse"
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path+"?limit=unlisted", nil)
	var failures []string
	headers := &logLeakSignedHeaders{path: path, t: t, sentinels: &s,
		fail: func(format string, args ...any) { failures = append(failures, fmt.Sprintf(format, args...)) }}
	transport := headers.wrap(testlog.TransportFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("request reached the handler")
	}))
	done := make(chan error, 1)
	go func() {
		_, err := transport.RoundTrip(req)
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "untracked query")
		require.Len(t, failures, 1, "the rejected audit is recorded on the test")
		require.Contains(t, failures[0], "untracked query")
	case <-time.After(time.Second):
		t.Fatal("the audit did not return an error to the signed transport")
	}
}

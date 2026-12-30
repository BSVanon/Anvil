package api

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/testlog"
	ohttp "github.com/chris-wood/ohttp-go"
	"github.com/stretchr/testify/require"
)

type logLeakPathCase struct {
	target, body  string
	status, calls int
	wantJSON      string
	check         func(*testing.T, *httptest.ResponseRecorder)
	checkLogs     func(*testing.T, testlog.Output)
	headers       http.Header
	successHeader http.Header
	successValues map[string]string
	engineFailure bool
	handler       http.Handler
}

type logLeakPathFixture func(*testing.T, *Server, *testlog.Sentinels, string) (logLeakPathCase, *int)

// A bespoke check reports the observed success counter after its assertions.
type logLeakCountedProbe func(*testing.T, func(int))

func TestLogLeakGT5GT6GT7RoutePaths(t *testing.T) {
	covered := make(map[string]bool)
	mark := func(pattern string) func(int) {
		return func(calls int) {
			if calls > 0 {
				covered[pattern] = true
			}
		}
	}
	for pattern, row := range logLeakRoutes {
		if row.probe != nil {
			t.Run(pattern, func(t *testing.T) { row.probe(t, mark(pattern)) })
		}
		if row.fixture == nil {
			continue
		}
		method, _, ok := strings.Cut(pattern, " ")
		if !ok {
			method = http.MethodPost
		}
		require.Contains(t, row.variants, "success", pattern)
		require.Contains(t, row.variants, "helper error", pattern)
		for _, variant := range row.variants {
			t.Run(pattern+"/"+variant, func(t *testing.T) {
				runLogLeakPathCase(t, pattern, method, variant, row, false, mark(pattern))
				if row.ohttp && (variant == "success" || variant == "helper error") {
					t.Run("inner", func(t *testing.T) {
						runLogLeakPathCase(t, pattern, method, variant, row, true, nil)
					})
				}
			})
		}
	}
	t.Run("coverage", func(t *testing.T) { checkLogLeakRouteClasses(t, covered) })
}

func runLogLeakPathCase(t *testing.T, pattern, method, variant string, row logLeakRoute, inner bool, record func(int)) {
	t.Helper()
	id := "GT-7/" + pattern + "/" + variant
	if inner {
		id += "/inner"
	}
	s := testlog.For(id)
	capture := testlog.Start(t)
	server := testServer(t)
	defer server.Close()
	test, calls := row.fixture(t, server, &s, variant)
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), method, test.target, strings.NewReader(test.body))
	setLogLeakHeaders(req, s)
	for name, values := range test.headers {
		req.Header[name] = values
	}
	handler := test.handler
	if handler == nil {
		handler = server.Handler()
	}
	if inner {
		logLeakOHTTP(t, server, handler, req, w)
	} else {
		handler.ServeHTTP(w, req)
	}
	require.Equal(t, test.calls, *calls, "real helper visits (HTTP %d %s)", w.Code, w.Body.String())
	if variant != "success" || test.status != 0 {
		require.Equal(t, test.status, w.Code, w.Body.String())
	}
	if variant == "success" {
		require.Positive(t, *calls)
		require.True(t, row.successful(w.Code), "undeclared success status %d", w.Code)
	}
	if variant == "helper error" {
		require.Positive(t, *calls)
	}
	testlog.RequireResponseJSON(t, w.Code, w.Result().Header, w.Body.Bytes())
	if test.wantJSON != "" {
		require.Equal(t, "application/json", w.Result().Header.Get("Content-Type"))
		requireLogLeakJSONEq(t, test.wantJSON, w.Body.String())
	}
	if test.check != nil {
		test.check(t, w)
	}
	if test.checkLogs != nil {
		test.checkLogs(t, capture.Finish())
	}
	for name, values := range test.successHeader {
		require.Equal(t, values, w.Result().Header.Values(name), name)
		w.Result().Header.Del(name)
	}
	if test.engineFailure {
		checkLogLeak(t, id, logLeakEngineFindings(t, s, capture, w, ""))
	} else if len(test.successValues) > 0 {
		body := w.Body.Bytes()
		masked := bytes.Clone(body)
		for field, value := range test.successValues {
			maskLogLeakField(masked, body, strings.Split(field, "."), value)
		}
		found := append(s.InOutput(capture.Finish()), s.InHeaders(w.Result().Header)...)
		checkLogLeak(t, id, append(found, s.Find("body", string(masked))...))
	} else {
		checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, w, row.successFields))
	}
	if variant == "success" && record != nil {
		record(*calls)
	}
}

func logLeakErrorJSON(message string) string {
	return fmt.Sprintf(`{"error":%q}`, message)
}

// Use an in-process outer transport. The gateway still decapsulates the
// request and runs the real mux before encapsulating the response.
func logLeakOHTTP(t *testing.T, srv *Server, handler http.Handler, req *http.Request, w *httptest.ResponseRecorder) {
	t.Helper()
	const origin = "https://node.invalid"
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 0, 0)
	outer := handler
	if handler == nil {
		outer = srv.Handler()
	}
	client := &http.Client{Transport: testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		outer.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
	transport := ohttpTestTransport{gatewayURL: origin, client: ohttp.NewDefaultClient(ohttpPublicConfigWithClient(t, client, origin)), outer: client}
	if !req.URL.IsAbs() {
		req.URL.Scheme = "https"
		req.URL.Host = "node.invalid"
	}
	req.Host = req.URL.Host
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	for name, values := range resp.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(resp.StatusCode)
	_, err = w.WriteString(logLeakResponse(t, resp))
	require.NoError(t, err)
}

func logLeakOHTTPGatewayRoute(t *testing.T, record func(int)) {
	// Both responses pass through the real POST gateway and across a counted
	// transaction-status lookup after decapsulation.
	const pattern = "POST /.well-known/ohttp-gateway"
	for _, variant := range []string{"success", "helper error"} {
		t.Run(variant, func(t *testing.T) {
			runLogLeakPathCase(t, pattern, http.MethodGet, variant, logLeakRoute{fixture: logLeakTxStatusPath, successFields: []string{"txid"}}, true, record)
		})
	}
}

package api

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ohttp "github.com/chris-wood/ohttp-go"
	"github.com/stretchr/testify/require"
)

type logLeakFetcher struct {
	err                    error
	status                 *spv.TxStatusResult
	statusCalls, beefCalls int
	panicValue             string
	beef                   []byte
	wantID                 string
	t                      *testing.T
}

func (f *logLeakFetcher) TxStatus(id string) (*spv.TxStatusResult, error) {
	f.statusCalls++
	if f.t != nil {
		require.Equal(f.t, f.wantID, id)
	}
	return f.status, f.err
}

func (f *logLeakFetcher) FetchBEEF(id string) ([]byte, string, error) {
	f.beefCalls++
	if f.t != nil {
		require.Equal(f.t, f.wantID, id)
	}
	if f.panicValue != "" {
		panic(f.panicValue)
	}
	return f.beef, "fixture", f.err
}

func TestLogLeakGT5GR4SanctionedSuccess(t *testing.T) {
	s := testlog.For("GT-5")
	capture := testlog.Start(t)
	server := testServer(t)
	f := &logLeakFetcher{status: &spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK", Source: "woc"}}
	server.proofFetcher = f
	w := logLeakDirect(t, server.Handler(), "GET", "/tx/"+s.TxID+"/status?probe="+s.Query, "", s)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 1, f.statusCalls)
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, s.TxID, body["txid"])
	require.Equal(t, "SEEN_ON_NETWORK", body["txStatus"])
	found := s.InOutput(capture.Finish())
	found = append(found, s.InHeaders(w.Result().Header)...)
	fields := logLeakRoutes["GET /tx/{txid}/status"].successFields
	found = append(found, successLeaks(s, w.Body.Bytes(), fields)...)
	testlog.Check(t, found)
	require.Equal(t, []testlog.Finding{{Surface: "body", Kind: "txid"}},
		successLeaks(s, []byte(`{"txid":"`+s.TxID+`","nested":{"txid":"`+s.TxID+`"}}`), fields))
	require.Equal(t, []testlog.Finding{{Surface: "body", Kind: "txid"}},
		successLeaks(s, []byte(`{"txid":"`+s.TxID+`","debug":"`+s.TxID+`","debug":""}`), fields))
}

func TestLogLeakGT5SidecarNameField(t *testing.T) {
	s := testlog.For(t.Name())
	fields := logLeakRoutes["POST /admin/sidecars"].successFields
	require.Empty(t, successLeaks(s, []byte(fmt.Sprintf(`{"name":%q}`, s.Form)), fields))
	require.Equal(t, []testlog.Finding{{Surface: "body", Kind: "form"}},
		successLeaks(s, []byte(fmt.Sprintf(`{"name":%q,"debug":%q}`, s.Form, s.Form)), fields))
	require.Equal(t, []testlog.Finding{{Surface: "body", Kind: "form"}},
		successLeaks(s, []byte(fmt.Sprintf(`{"name":%q,"name":""}`, s.Form)), fields))
}

func TestLogLeakGT6GR3FixedErrorShapes(t *testing.T) {
	tests := []struct {
		name, path, message string
		status, calls       int
		upstream            bool
	}{
		{"syntax", "/tx/{path}/status", "txid must be 64 hex characters", 400, 0, false},
		{"missing", "/tx/{txid}/status", "transaction not found", 404, 1, false},
		{"status", "/tx/{txid}/status", "tx status lookup unavailable", 502, 1, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := testlog.For("GT-6/" + tc.name)
			capture := testlog.Start(t)
			server := testServer(t)
			f := &logLeakFetcher{status: &spv.TxStatusResult{}}
			if tc.upstream {
				f.err = errors.New(s.Upstream)
			}
			server.proofFetcher = f
			target := strings.NewReplacer("{txid}", s.TxID, "{path}", s.Path).Replace(tc.path)
			w := logLeakDirect(t, server.Handler(), "GET", target+"?probe="+s.Query, "", s)
			logLeakPublicError(tc.status, tc.message).withHeaders(corsHeaders.header(false)).
				check(t, w.Code, w.Result().Header, w.Body.String(), s)
			require.Equal(t, tc.calls, f.statusCalls)
			found := append(s.InOutput(capture.Finish()), s.InHeaders(w.Result().Header)...)
			checkLogLeak(t, "GT-6/"+tc.name, append(found, s.Find("body", w.Body.String())...))
		})
	}
}

func TestLogLeakGT7GR7HelperVisits(t *testing.T) {
	for _, failure := range []string{"success", "not found", "upstream error", "subject mismatch"} {
		t.Run(failure, func(t *testing.T) {
			s := testlog.For("GT-7/" + failure)
			capture := testlog.Start(t)
			server := testServer(t)
			f := &logLeakFetcher{status: &spv.TxStatusResult{Found: failure == "success", Status: "SEEN_ON_NETWORK", Source: "woc"}}
			server.proofFetcher = f
			want, route, statusCalls, beefCalls := 404, "status", 1, 0
			switch failure {
			case "success":
				want = 200
			case "upstream error":
				f.err = errors.New(s.Upstream)
				fallthrough
			case "subject mismatch":
				route, statusCalls, beefCalls = "beef", 0, 1
			}
			w := logLeakDirect(t, server.Handler(), "GET", "/tx/"+s.TxID+"/"+route, "", s)
			require.Equal(t, want, w.Code)
			require.Equal(t, statusCalls, f.statusCalls)
			require.Equal(t, beefCalls, f.beefCalls)
			found := append(s.InOutput(capture.Finish()), s.InHeaders(w.Result().Header)...)
			if failure == "upstream error" {
				checkLogLeak(t, "GT-7/beef", found)
			} else {
				testlog.Check(t, found)
			}
		})
	}
}

func TestLogLeakGT14GR1GR3Refusals(t *testing.T) {
	t.Run("OHTTP", func(t *testing.T) { logLeakOHTTPRefusals(t, nil) })
	t.Run("paid route rate limit", logLeakPaidRateLimit)
}

func logLeakOHTTPRefusals(t *testing.T, wrapPlain func(http.Handler) http.Handler) {
	s := testlog.For("GT-14")
	capture := testlog.Start(t)
	server := testServerWithPaymentGate(t, 10)
	installTestOHTTP(t, server, ohttpgateway.Options{PerMinute: 2}, 1024, 0)
	ts := httptest.NewUnstartedServer(server.Handler())
	ts.Config.ErrorLog = capture.ErrorLog()
	ts.Start()
	defer ts.Close()
	client := ohttp.NewDefaultClient(logLeakOHTTPPublicConfig(t, ts.Client(), ts.URL, &s))
	plainHandler := server.Handler()
	if wrapPlain != nil {
		plainHandler = wrapPlain(plainHandler)
	}
	var found []testlog.Finding
	for _, row := range []struct {
		path string
		code int
	}{
		{"/admin/node?probe=" + s.Query, http.StatusUnauthorized},
		{"/stats?probe=" + s.Query, http.StatusPaymentRequired},
	} {
		req := httptest.NewRequest(http.MethodGet, "https://node.invalid"+row.path, nil)
		setLogLeakHeaders(req, s)
		plain := logLeakDirect(t, plainHandler, http.MethodGet, row.path, "", s)
		auditLogLeakRequest(t, req, &s)
		prepared, err := prepareOHTTP(req, client)
		require.NoError(t, err)
		res, err := prepared.post(req.Context(), ts.URL, ts.Client())
		require.NoError(t, err)
		require.Equal(t, row.code, res.StatusCode)
		require.Equal(t, row.code, plain.Code)
		body := logLeakResponse(t, res)
		contract := logLeakPublicError(http.StatusUnauthorized, "authentication required")
		if row.code == http.StatusPaymentRequired {
			contract = logLeakJSONContract(row.code, fmt.Sprintf(
				`{"amount_sats":10,"payee_locking_script_hex":%q,"accepts":["X-Bsv-Payment"],"code":"ERR_PAYMENT_REQUIRED"}`,
				testPayeeScript(t)))
		}
		profile := brc31Headers
		if row.code == http.StatusPaymentRequired {
			profile = privateCORSHeaders
		}
		contract.withHeaders(profile.header(false)).check(t, plain.Code, plain.Result().Header, plain.Body.String(), s)
		contract.withHeaders(profile.header(true)).check(t, res.StatusCode, res.Header, body, s)
		found = append(found, s.InHeaders(plain.Result().Header)...)
		found = append(found, s.Find("inner body", body)...)
		found = append(found, s.InHeaders(res.Header)...)
	}
	limitedReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://node.invalid/stats?probe="+s.Query, nil)
	auditLogLeakRequest(t, limitedReq, &s)
	limited, err := prepareOHTTP(limitedReq, client)
	require.NoError(t, err)
	for _, row := range []struct {
		payload           []byte
		code              int
		want, description string
	}{
		{[]byte(strings.Repeat(s.Body, 1024)), 413, "ERR_OHTTP_REQUEST_TOO_LARGE", "The encapsulated request is too large."},
		{limited.body, 429, "ERR_OHTTP_RATE_LIMITED", "Too many OHTTP requests. Please retry later."},
	} {
		answer := postOuterOHTTP(t, ts.URL, ohttpRequestType, row.payload)
		headers := corsHeaders.header(false)
		if row.code == http.StatusTooManyRequests {
			headers.Set("Retry-After", "60")
		}
		logLeakCodedError(row.code, row.want, row.description).withHeaders(headers, "Content-Length", "Date").
			check(t, answer.status, answer.header, string(answer.body), s)
		if row.code == http.StatusTooManyRequests {
			require.Equal(t, "60", answer.header.Get("Retry-After"))
		}
		found = append(found, s.Find("outer body", string(answer.body))...)
		found = append(found, s.InHeaders(answer.header)...)
	}
	ts.Close()
	checkLogLeak(t, "GT-14", append(found, s.InOutput(capture.Finish())...))
}

type logLeakPanicEngine struct {
	*engine.Engine
	value string
	calls chan struct{}
}

func (e logLeakPanicEngine) Submit(context.Context, overlay.TaggedBEEF, engine.SumbitMode, engine.OnSteakReady) (overlay.Steak, error) {
	e.calls <- struct{}{}
	panic(e.value)
}

func logLeakLegacyPanic(t *testing.T) {
	s := testlog.For("GT-4/legacy")
	capture := testlog.Start(t)
	backend := logLeakPanicEngine{value: s.Panic, calls: make(chan struct{}, 1)}
	shim := &legacyshim.Shim{Engine: backend}
	server := testServer(t)
	mux := http.NewServeMux()
	shim.Register(mux, server.CorsWrap)
	w := logLeakDirect(t, mux, http.MethodPost, "/overlay/submit?probe="+s.Query,
		fmt.Sprintf(`{"beef":%q,"topics":[%q]}`, base64.StdEncoding.EncodeToString([]byte(s.Body)), s.Query), s)
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Len(t, backend.calls, 1)
	requireLogLeakJSONEq(t, `{"error":"internal error while submitting"}`, w.Body.String())
	out := capture.Finish()
	require.Contains(t, out.Log, "overlay engine panicked")
	found := append(s.InOutput(out), s.InHeaders(w.Result().Header)...)
	checkLogLeak(t, "GT-4/legacy", append(found, s.Find("body", w.Body.String())...))
}

func logLeakBEEFPanic(t *testing.T) {
	s := testlog.For("GT-4/beef")
	capture := testlog.Start(t)
	server := testServer(t)
	txid, cached, _ := makeRefreshBEEFs(t, server, false)
	s.TxID = txid
	_, err := server.proofStore.StoreBEEF(cached)
	require.NoError(t, err)
	fetch := &logLeakFetcher{panicValue: s.Panic}
	server.proofFetcher = fetch
	w := logLeakDirect(t, server.Handler(), "GET", "/tx/"+txid+"/beef", "", s)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "false", w.Result().Header.Get("X-BEEF-Subject-Proven"))
	out := capture.Finish()
	require.Contains(t, out.Log, "cached BEEF refresh panicked")
	require.Contains(t, out.Log, "panic_type=string")
	require.Contains(t, out.Log, `stack="goroutine `)
	require.Contains(t, out.Log, "(*logLeakFetcher).FetchBEEF")
	require.NotContains(t, out.Log, s.Panic)
	require.Equal(t, 1, fetch.beefCalls)
	stored, err := server.proofStore.GetBEEF(txid)
	require.NoError(t, err)
	require.Equal(t, cached, stored)
	requireLogLeakJSONEq(t, fmt.Sprintf(`{"txid":%q,"beef":%q,"source":"cached","confidence":"unconfirmed"}`, txid, hex.EncodeToString(cached)), w.Body.String())
	found := append(s.InOutput(out), s.InHeaders(w.Result().Header)...)
	checkLogLeak(t, "GT-4/beef", append(found, successLeaks(s, w.Body.Bytes(), []string{"txid"})...))
}

func logLeakPaidRateLimit(t *testing.T) {
	s := testlog.For("GT-14/paid")
	capture := testlog.Start(t)
	srv := testServerWithPaymentGate(t, 10)
	t.Cleanup(srv.Close)
	srv.rateLimiter = NewRateLimiterWithBurst(1, 1, false, 1)
	rebuildRoutes(srv)
	handler := srv.Handler()
	target := "/topics/" + s.Path + "?probe=" + s.Query
	first := logLeakDirect(t, handler, http.MethodGet, target, "", s)
	second := logLeakDirect(t, handler, http.MethodGet, target, "", s)
	require.Equal(t, http.StatusPaymentRequired, first.Code)
	require.Equal(t, http.StatusTooManyRequests, second.Code)
	require.Equal(t, "1", second.Result().Header.Get("Retry-After"))
	requireLogLeakJSONEq(t, `{"error":"rate limit exceeded"}`, second.Body.String())
	found := s.InOutput(capture.Finish())
	for _, w := range []*httptest.ResponseRecorder{first, second} {
		found = append(found, s.Find("body", w.Body.String())...)
		found = append(found, s.InHeaders(w.Result().Header)...)
	}
	checkLogLeak(t, "GT-14/paid", found)
}

func logLeakOHTTPPanic(t *testing.T) {
	s := testlog.For("GT-4/ohttp")
	capture := testlog.Start(t)
	server := testServer(t)
	t.Cleanup(server.Close)
	server.Mux().HandleFunc("GET /panic-probe", func(http.ResponseWriter, *http.Request) { panic(s.Panic) })
	installTestOHTTP(t, server, ohttpgateway.Options{}, 0, 0)
	ts := httptest.NewUnstartedServer(server.Handler())
	ts.Config.ErrorLog = capture.ErrorLog()
	ts.Start()
	defer ts.Close()
	client := ohttp.NewDefaultClient(logLeakOHTTPPublicConfig(t, ts.Client(), ts.URL, &s))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://node.invalid/panic-probe?probe="+s.Query, nil)
	auditLogLeakRequest(t, req, &s)
	prepared, err := prepareOHTTP(req, client)
	require.NoError(t, err)
	res, err := prepared.post(req.Context(), ts.URL, ts.Client())
	require.NoError(t, err)
	require.Equal(t, http.StatusInternalServerError, res.StatusCode)
	body := logLeakResponse(t, res)
	requireLogLeakJSONEq(t, `{"status":"error","code":"ERR_OHTTP_INNER_FAILED","description":"The inner request failed.","error":"The inner request failed."}`, body)
	ts.Close()
	found := append(s.InOutput(capture.Finish()), s.InHeaders(res.Header)...)
	testlog.Check(t, append(found, s.Find("body", body)...))
}

func logLeakAnswerFindings(t *testing.T, s testlog.Sentinels, capture *testlog.Capture, w *httptest.ResponseRecorder, fields []string) []testlog.Finding {
	t.Helper()
	testlog.RequireResponseJSON(t, w.Code, w.Result().Header, w.Body.Bytes())
	found := append(s.InHeaders(w.Result().Header), s.InOutput(capture.Finish())...)
	if w.Code >= 200 && w.Code < 300 {
		return append(found, successLeaks(s, w.Body.Bytes(), fields)...)
	}
	return append(found, s.Find("body", w.Body.String())...)
}

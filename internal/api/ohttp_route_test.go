package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/clientkey"
	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	ohttp "github.com/chris-wood/ohttp-go"
)

type outerOHTTPAnswer struct {
	status int
	header http.Header
	body   []byte
}

func postOuterOHTTP(t *testing.T, base, contentType string, body []byte) outerOHTTPAnswer {
	t.Helper()
	request, _ := http.NewRequest(http.MethodPost, base+ohttpGatewayPath, bytes.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return outerOHTTPAnswer{status: response.StatusCode, header: response.Header.Clone(), body: raw}
}

func outerCode(t *testing.T, answer outerOHTTPAnswer, status int, code string) {
	t.Helper()
	var body codedError
	if err := json.Unmarshal(answer.body, &body); err != nil || answer.status != status || body.Code != code {
		t.Fatalf("outer answer = %d %s, want %d %s", answer.status, answer.body, status, code)
	}
}

func outerUnknownKeyProblem(t *testing.T, answer outerOHTTPAnswer) {
	t.Helper()
	var problem map[string]any
	if err := json.Unmarshal(answer.body, &problem); err != nil || answer.status != http.StatusUnprocessableEntity ||
		answer.header.Get("Content-Type") != "application/problem+json" ||
		problem["type"] != "https://iana.org/assignments/http-problem-types#ohttp-key" ||
		problem["title"] != "OHTTP key configuration unavailable" ||
		problem["detail"] != "The OHTTP key is not accepted. Fetch a fresh key configuration and retry." ||
		problem["status"] != float64(http.StatusUnprocessableEntity) {
		t.Fatalf("unknown-key problem = %d %s %v", answer.status, answer.body, answer.header)
	}
}

func TestOHTTPPublicRouteDiscoveryCORSAndFixedOuterRefusals(t *testing.T) {
	srv := testServer(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	response, err := http.Get(ts.URL + ohttpGatewayPath)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(response.Body)
	response.Body.Close()
	outerCode(t, outerOHTTPAnswer{status: response.StatusCode, body: raw}, http.StatusNotFound, "ERR_OHTTP_DISABLED")
	outerCode(t, postOuterOHTTP(t, ts.URL, ohttpRequestType, []byte("off")), http.StatusNotFound, "ERR_OHTTP_DISABLED")

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		request, _ := http.NewRequest(http.MethodOptions, ts.URL+ohttpGatewayPath, nil)
		request.Header.Set("Origin", "https://client.invalid")
		request.Header.Set("Access-Control-Request-Method", method)
		preflight, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		preflight.Body.Close()
		if preflight.StatusCode != http.StatusNoContent || preflight.Header.Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s preflight = %d %v", method, preflight.StatusCode, preflight.Header)
		}
	}

	installTestOHTTP(t, srv, ohttpgateway.Options{}, 128, 1<<20)
	config := ohttpPublicConfig(t, ts.URL)
	if len(config.PublicKeyBytes) == 0 {
		t.Fatal("key discovery returned no public key")
	}
	marker := "must-not-echo-ciphertext"
	answer := postOuterOHTTP(t, ts.URL, "application/json", []byte(marker))
	outerCode(t, answer, http.StatusUnsupportedMediaType, "ERR_OHTTP_CONTENT_TYPE")
	if bytes.Contains(answer.body, []byte(marker)) {
		t.Fatal("wrong-content-type error echoed input")
	}
	outerCode(t, postOuterOHTTP(t, ts.URL, ohttpRequestType+"; charset=binary", []byte{0}), http.StatusUnsupportedMediaType, "ERR_OHTTP_CONTENT_TYPE")
	outerCode(t, postOuterOHTTP(t, ts.URL, ohttpRequestType, bytes.Repeat([]byte{1}, 129)), http.StatusRequestEntityTooLarge, "ERR_OHTTP_REQUEST_TOO_LARGE")
	outerCode(t, postOuterOHTTP(t, ts.URL, ohttpRequestType, []byte{0}), http.StatusBadRequest, "ERR_OHTTP_DECRYPT_FAILED")

	client := ohttp.NewDefaultClient(config)
	inner, _ := http.NewRequest(http.MethodGet, "https://node.invalid/status", nil)
	prepared, err := prepareOHTTP(inner, client)
	if err != nil {
		t.Fatal(err)
	}
	unknown := append([]byte(nil), prepared.body...)
	unknown[0]++
	unknownAnswer := postOuterOHTTP(t, ts.URL, ohttpRequestType, unknown)
	outerUnknownKeyProblem(t, unknownAnswer)
	corrupt := append([]byte(nil), prepared.body...)
	corrupt[len(corrupt)-1] ^= 0xff
	outerCode(t, postOuterOHTTP(t, ts.URL, ohttpRequestType, corrupt), http.StatusBadRequest, "ERR_OHTTP_DECRYPT_FAILED")
}

func TestOHTTPUsesOwnBucketAndSharedInnerAddressLimits(t *testing.T) {
	srv := testServer(t)
	srv.rateLimiter = NewRateLimiterWithBurst(1, 1, false, 1)
	var calls atomic.Int64
	srv.mux.HandleFunc("GET /ohttp-probe", srv.openPublic(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Connection", "X-Response-Hop")
		w.Header().Set("X-Response-Hop", "secret")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"remote": r.RemoteAddr, "host": r.Host, "has_address": clientkey.HasClientAddress(r),
			"forwarded": r.Header.Get("Forwarded"), "xff": r.Header.Get("X-Forwarded-For"),
			"real": r.Header.Get("X-Real-IP"), "true": r.Header.Get("True-Client-IP"),
			"cf": r.Header.Get("CF-Connecting-IP"), "client": r.Header.Get("X-Client-IP"), "hop": r.Header.Get("X-Hop-Secret"),
		})
	}))
	installTestOHTTP(t, srv, ohttpgateway.Options{PerMinute: 2}, 2<<20, 1<<20)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	client := ohttp.NewDefaultClient(ohttpPublicConfig(t, ts.URL))
	transport := ohttpTestTransport{gatewayURL: ts.URL, client: client}
	for i := 0; i < 2; i++ {
		inner, _ := http.NewRequest(http.MethodGet, "https://node.invalid/ohttp-probe", nil)
		inner.Header.Set("Forwarded", "for=203.0.113.9")
		inner.Header.Set("X-Forwarded-For", "203.0.113.9")
		inner.Header.Set("X-Real-IP", "203.0.113.9")
		inner.Header.Set("True-Client-IP", "203.0.113.9")
		inner.Header.Set("CF-Connecting-IP", "203.0.113.9")
		inner.Header.Set("X-Client-IP", "203.0.113.9")
		inner.Header.Set("Connection", "X-Hop-Secret")
		inner.Header.Set("X-Hop-Secret", "secret")
		response, err := transport.RoundTrip(inner)
		if err != nil {
			t.Fatal(err)
		}
		if response.Header.Get("Connection") != "" || response.Header.Get("X-Response-Hop") != "" {
			t.Fatalf("inner response retained hop-by-hop headers: %v", response.Header)
		}
		value := ohttpJSON(t, response)
		if response.StatusCode != http.StatusOK || value["remote"] != ohttpRemoteAddr || value["host"] != "node.invalid" || value["has_address"] != false ||
			value["forwarded"] != "" || value["xff"] != "" || value["real"] != "" || value["true"] != "" ||
			value["cf"] != "" || value["client"] != "" || value["hop"] != "" {
			t.Fatalf("inner privacy view = %d %v", response.StatusCode, value)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("inner per-address limiter admitted %d calls, want 2", calls.Load())
	}
	inner, _ := http.NewRequest(http.MethodGet, "https://node.invalid/ohttp-probe", nil)
	prepared, _ := prepareOHTTP(inner, client)
	outerCode(t, postOuterOHTTP(t, ts.URL, ohttpRequestType, prepared.body), http.StatusTooManyRequests, "ERR_OHTTP_RATE_LIMITED")
}

func TestOHTTPTargetAndStreamingPoliciesAreEncapsulated(t *testing.T) {
	srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.PublicURL = "https://node.invalid" })
	var acceptHandlerCalls atomic.Int64
	srv.mux.HandleFunc("GET /accept-sse", func(w http.ResponseWriter, _ *http.Request) { acceptHandlerCalls.Add(1); w.WriteHeader(http.StatusOK) })
	srv.mux.HandleFunc("GET /answer-sse", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: x\n\n"))
	})
	srv.mux.HandleFunc("GET /flush", func(w http.ResponseWriter, _ *http.Request) { w.(http.Flusher).Flush() })
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 2<<20, 1<<20)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	client := ohttp.NewDefaultClient(ohttpPublicConfig(t, ts.URL))
	transport := ohttpTestTransport{gatewayURL: ts.URL, client: client}

	for _, test := range []struct {
		name, target, host, accept, code string
	}{
		{"other authority", "https://other.invalid/status", "other.invalid", "", "ERR_OHTTP_TARGET_REFUSED"},
		{"nested", "https://node.invalid" + ohttpGatewayPath, "", "", "ERR_OHTTP_TARGET_REFUSED"},
		{"accept SSE", "https://node.invalid/accept-sse", "", "text/event-stream", "ERR_OHTTP_STREAM_REFUSED"},
		{"answer SSE", "https://node.invalid/answer-sse", "", "", "ERR_OHTTP_STREAM_REFUSED"},
		{"flush", "https://node.invalid/flush", "", "", "ERR_OHTTP_STREAM_REFUSED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, _ := http.NewRequest(http.MethodGet, test.target, nil)
			request.Host = test.host
			if test.accept != "" {
				request.Header.Set("Accept", test.accept)
			}
			response, err := transport.RoundTrip(request)
			if err != nil {
				t.Fatal(err)
			}
			requireOHTTPCode(t, response, http.StatusBadRequest, test.code)
		})
	}
	if acceptHandlerCalls.Load() != 0 {
		t.Fatal("Accept: text/event-stream reached the inner handler")
	}
	request, _ := http.NewRequest(http.MethodGet, "https://node.invalid/status", nil)
	request.Host = "node.invalid"
	response, err := transport.RoundTrip(request)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("public authority = %v, status=%v", err, response)
	}
	response.Body.Close()
	request, _ = http.NewRequest(http.MethodGet, "https:/status", nil)
	if request.URL.Scheme != "https" || request.URL.Host != "" || request.Host != "" {
		t.Fatalf("empty authority request = scheme %q, URL host %q, request host %q", request.URL.Scheme, request.URL.Host, request.Host)
	}
	response, err = transport.RoundTrip(request)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("empty authority = %v, status=%v", err, response)
	}
	response.Body.Close()
	request, _ = http.NewRequest(http.MethodGet, "/status", nil)
	response, err = transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	requireOHTTPCode(t, response, http.StatusBadRequest, "ERR_OHTTP_INVALID_REQUEST")
}

func TestOHTTPResponseCapAndDeadlineAreEncapsulated(t *testing.T) {
	srv := testServer(t)
	srv.mux.HandleFunc("GET /large", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(strings.Repeat("x", 65))) })
	srv.mux.HandleFunc("GET /large-header", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Large", strings.Repeat("x", 65))
		w.WriteHeader(http.StatusNoContent)
	})
	release := make(chan struct{})
	srv.mux.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) { <-release; w.WriteHeader(http.StatusNoContent) })
	srv.ohttpDeadline = 10 * time.Millisecond
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 2<<20, 64)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	client := ohttp.NewDefaultClient(ohttpPublicConfig(t, ts.URL))
	transport := ohttpTestTransport{gatewayURL: ts.URL, client: client}
	for _, test := range []struct {
		path string
		code int
		err  string
	}{{"/large", http.StatusBadGateway, "ERR_OHTTP_RESPONSE_TOO_LARGE"},
		{"/large-header", http.StatusBadGateway, "ERR_OHTTP_RESPONSE_TOO_LARGE"},
		{"/slow", http.StatusGatewayTimeout, "ERR_OHTTP_DEADLINE"}} {
		request, _ := http.NewRequest(http.MethodGet, "https://node.invalid"+test.path, nil)
		response, err := transport.RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		requireOHTTPCode(t, response, test.code, test.err)
	}
	close(release)
}

func TestOHTTPRejectsInnerTrailer(t *testing.T) {
	srv := testServer(t)
	var calls atomic.Int64
	srv.mux.HandleFunc("POST /trailer", func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 2<<20, 1<<20)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	client := ohttp.NewDefaultClient(ohttpPublicConfig(t, ts.URL))
	inner, err := http.NewRequest(http.MethodPost, "https://node.invalid/trailer", strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	inner.Trailer = http.Header{"X-Inner-Trailer": {"must-not-reach-handler"}}
	prepared, err := prepareOHTTP(inner, client)
	if err != nil {
		t.Fatal(err)
	}
	response, err := prepared.post(context.Background(), ts.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	requireOHTTPCode(t, response, http.StatusBadRequest, "ERR_OHTTP_INVALID_REQUEST")
	if calls.Load() != 0 {
		t.Fatal("inner request with trailers reached the handler")
	}
}

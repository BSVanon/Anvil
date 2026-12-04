package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	ohttp "github.com/chris-wood/ohttp-go"
)

func firstOHTTPConfig(t *testing.T, raw []byte) ohttp.PublicConfig {
	t.Helper()
	if len(raw) < 3 {
		t.Fatal("short OHTTP configuration list")
	}
	length := int(raw[0])<<8 | int(raw[1])
	if length != len(raw)-2 {
		t.Fatalf("OHTTP configuration length = %d, body = %d", length, len(raw)-2)
	}
	config, err := ohttp.UnmarshalPublicConfig(raw[2:])
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestOHTTPInnerPanicReturnsFixedErrorAndServerContinues(t *testing.T) {
	srv := testServer(t)
	srv.mux.HandleFunc("GET /panic", func(http.ResponseWriter, *http.Request) { panic("test panic") })
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 2<<20, 1<<20)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	transport := ohttpTestTransport{gatewayURL: ts.URL, client: ohttp.NewDefaultClient(ohttpPublicConfig(t, ts.URL))}

	request, _ := http.NewRequest(http.MethodGet, "https://node.invalid/panic", nil)
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	requireOHTTPCode(t, response, http.StatusInternalServerError, "ERR_OHTTP_INNER_FAILED")

	request, _ = http.NewRequest(http.MethodGet, "https://node.invalid/status", nil)
	response, err = transport.RoundTrip(request)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("request after inner panic = response %v, error %v", response, err)
	}
	response.Body.Close()
}

func TestOHTTPInFlightSlotOutlivesDeadline(t *testing.T) {
	srv := testServer(t)
	release := make(chan struct{})
	finished := make(chan struct{})
	srv.mux.HandleFunc("GET /ignores-context", func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusNoContent)
		close(finished)
	})
	srv.ohttpDeadline = 10 * time.Millisecond
	gateway := openTestOHTTP(t, ohttpgateway.Options{})
	srv.publicURL = "https://node.invalid"
	srv.SetOHTTP(gateway, 2<<20, 1<<20, 1, 10)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	transport := ohttpTestTransport{gatewayURL: ts.URL, client: ohttp.NewDefaultClient(ohttpPublicConfig(t, ts.URL))}

	request, _ := http.NewRequest(http.MethodGet, "https://node.invalid/ignores-context", nil)
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	requireOHTTPCode(t, response, http.StatusGatewayTimeout, "ERR_OHTTP_DEADLINE")

	request, _ = http.NewRequest(http.MethodGet, "https://node.invalid/status", nil)
	response, err = transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	requireOHTTPCode(t, response, http.StatusServiceUnavailable, "ERR_OHTTP_BUSY")
	close(release)
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("inner handler did not finish after release")
	}
}

func TestOHTTPSharedWorkLimiterChargesEveryUnit(t *testing.T) {
	srv := testServer(t)
	srv.messageCopyLimiter = NewRateLimiterWithBurst(1, 1, false, 1)
	srv.mux.HandleFunc("GET /work", func(w http.ResponseWriter, r *http.Request) {
		if srv.chargeCopies(w, r, 1) {
			w.WriteHeader(http.StatusNoContent)
		}
	})
	gateway := openTestOHTTP(t, ohttpgateway.Options{})
	srv.publicURL = "https://node.invalid"
	srv.SetOHTTP(gateway, 2<<20, 1<<20, 64, 2)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	transport := ohttpTestTransport{gatewayURL: ts.URL, client: ohttp.NewDefaultClient(ohttpPublicConfig(t, ts.URL))}

	for i := 0; i < 3; i++ {
		request, _ := http.NewRequest(http.MethodGet, "https://node.invalid/work", nil)
		response, err := transport.RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			if response.StatusCode != http.StatusNoContent {
				t.Fatalf("shared allowance request %d = %d", i+1, response.StatusCode)
			}
			response.Body.Close()
			continue
		}
		requireOHTTPCode(t, response, http.StatusTooManyRequests, "ERR_RATE_LIMITED")
	}
}

func TestOHTTPOuterAddressLimitPreservesGatewayAllowance(t *testing.T) {
	srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.RateLimit = 1 })
	installTestOHTTP(t, srv, ohttpgateway.Options{PerMinute: 11}, 2<<20, 1<<20)
	client := ohttp.NewDefaultClient(firstOHTTPConfig(t, srv.ohttpOrNil().Configs()))
	inner, _ := http.NewRequest(http.MethodGet, "https://node.invalid/status", nil)
	prepared, err := prepareOHTTP(inner, client)
	if err != nil {
		t.Fatal(err)
	}
	serve := func(remote string) int {
		request := httptest.NewRequest(http.MethodPost, ohttpGatewayPath, bytes.NewReader(prepared.body))
		request.RemoteAddr = remote
		request.Header.Set("Content-Type", ohttpRequestType)
		recorder := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recorder, request)
		return recorder.Code
	}
	for i := 0; i < 10; i++ {
		if status := serve("198.51.100.10:1000"); status != http.StatusOK {
			t.Fatalf("outer request %d = %d", i+1, status)
		}
	}
	if status := serve("198.51.100.10:1000"); status != http.StatusTooManyRequests {
		t.Fatalf("same address after burst = %d", status)
	}
	if status := serve("198.51.100.11:1000"); status != http.StatusOK {
		t.Fatalf("other address after first address was limited = %d", status)
	}
}

func TestOHTTPSizeChecksDoNotSpendGatewayBucket(t *testing.T) {
	srv := testServer(t)
	installTestOHTTP(t, srv, ohttpgateway.Options{PerMinute: 1}, 128, 1<<20)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	config := ohttpPublicConfig(t, ts.URL)
	outerCode(t, postOuterOHTTP(t, ts.URL, "application/json", []byte("invalid")), http.StatusUnsupportedMediaType, "ERR_OHTTP_CONTENT_TYPE")
	outerCode(t, postOuterOHTTP(t, ts.URL, ohttpRequestType, bytes.Repeat([]byte{1}, 129)), http.StatusRequestEntityTooLarge, "ERR_OHTTP_REQUEST_TOO_LARGE")
	inner, _ := http.NewRequest(http.MethodGet, "https://node.invalid/status", nil)
	prepared, err := prepareOHTTP(inner, ohttp.NewDefaultClient(config))
	if err != nil {
		t.Fatal(err)
	}
	if answer := postOuterOHTTP(t, ts.URL, ohttpRequestType, prepared.body); answer.status != http.StatusOK {
		t.Fatalf("valid request after pre-bucket refusals = %d %s", answer.status, answer.body)
	}
}

func TestOHTTPRejectsDecodedHeadersOver64KiB(t *testing.T) {
	srv := testServer(t)
	var calls atomic.Int64
	srv.mux.HandleFunc("GET /large-request-header", func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	installTestOHTTP(t, srv, ohttpgateway.Options{}, 2<<20, 1<<20)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	transport := ohttpTestTransport{gatewayURL: ts.URL, client: ohttp.NewDefaultClient(ohttpPublicConfig(t, ts.URL))}
	request, _ := http.NewRequest(http.MethodGet, "https://node.invalid/large-request-header", nil)
	request.Header.Set("X-Large", strings.Repeat("x", maxOHTTPInnerHeaderBytes))
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	requireOHTTPCode(t, response, http.StatusBadRequest, "ERR_OHTTP_INVALID_REQUEST")
	if calls.Load() != 0 {
		t.Fatal("oversized decoded headers reached the inner handler")
	}
}

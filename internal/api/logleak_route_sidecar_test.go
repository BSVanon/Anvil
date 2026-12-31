package api

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ohttp "github.com/chris-wood/ohttp-go"
	"github.com/stretchr/testify/require"
)

func logLeakSidecarPath(method string) logLeakCountedProbe {
	return func(t *testing.T, checks *logLeakProbeChecks) {
		for _, variant := range []string{"success", "helper error"} {
			checks.runStep(t, variant, variant != "success", func(t *testing.T) {
				logLeakSidecarCall(t, method, variant, method == http.MethodPost, checks)
			})
		}
	}
}

func logLeakSidecarCall(t *testing.T, method, variant string, inner bool, checks *logLeakProbeChecks) {
	t.Helper()
	id := "GT-7/" + method + " /svc//" + variant
	s := testlog.For(id)
	capture := testlog.Start(t)
	stub := newSidecarStub(t, func(w http.ResponseWriter, _ sidecarCall) {
		w.Header().Set("X-Upstream-Private", s.Upstream)
		if variant == "helper error" {
			http.Error(w, s.Upstream, http.StatusPaymentRequired)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"served":true}`)
	})
	registry, _ := runSidecarRegistry(t, stub.server.URL, func(entry *sidecar.Entry) {
		entry.Name = s.Form
		entry.Auth = "brc31"
		entry.Methods = []string{method}
	})
	_, identity, wallet := newKeyWallet(t)
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Wallet, cfg.IdentityPub = wallet, identity
	})
	defer srv.Close()
	srv.SetSidecars(registry)
	if inner {
		installTestOHTTP(t, srv, ohttpgateway.Options{}, 0, 0)
	}
	if inner && checks.wrapHandler != nil {
		// OHTTP dispatches inner requests through the server's own mux.
		mux := http.NewServeMux()
		mux.Handle(logLeakAuthPath, checks.wrapHandler(srv, srv.mux))
		mux.Handle("/", srv.mux)
		srv.mux = mux
	}
	handler := srv.Handler()
	if checks.wrapHandler != nil {
		handler = checks.wrapHandler(srv, handler)
	}
	outer := httptest.NewUnstartedServer(handler)
	outer.Config.ErrorLog = capture.ErrorLog()
	outer.Start()
	defer outer.Close()
	client := outer.Client()
	if inner {
		srv.publicURL = outer.URL
		config := logLeakOHTTPPublicConfig(t, outer.Client(), outer.URL, &s)
		client = &http.Client{
			Timeout: 5 * time.Second,
			Transport: ohttpTestTransport{
				gatewayURL: outer.URL,
				client:     ohttp.NewDefaultClient(config),
				outer:      outer.Client(),
			},
		}
	}
	_, _, caller := newKeyWallet(t)
	query := "value=" + s.Query
	path := "/" + s.Path
	var payload []byte
	if method != http.MethodGet {
		payload = []byte(fmt.Sprintf(`{"value":%q}`, s.Body))
	}
	headers := &logLeakSignedHeaders{path: "/svc/" + s.Form + path, t: t, sentinels: &s}
	wrappedClient := *client
	wrappedClient.Transport = headers.wrap(client.Transport)
	target := outer.URL + headers.path + "?" + query
	requestHeaders := map[string]string{"content-type": "application/json"}
	response, err := authhttp.New(caller, authhttp.WithHttpClient(&wrappedClient), authhttp.WithoutLogging()).Fetch(t.Context(),
		target, &authhttp.SimplifiedFetchRequestOptions{
			Method: method, Body: payload,
			Headers: requestHeaders,
		})
	require.NoError(t, err)
	body := logLeakResponse(t, response)
	recorded := stub.recorded()
	require.Len(t, recorded, 1, "real forward calls")
	require.Equal(t, method, recorded[0].method)
	require.Equal(t, path, recorded[0].path)
	require.Equal(t, query, recorded[0].query)
	require.Equal(t, string(payload), string(recorded[0].body))
	if variant == "helper error" {
		failure := sidecar.Unavailable(http.StatusBadGateway)
		dynamic := logLeakAuthResponseHeaders
		if !inner {
			dynamic = append(append([]string(nil), dynamic...), "Content-Length", "Date")
		}
		logLeakCodedError(failure.Status, failure.Code, failure.Description).
			withHeaders(brc31Headers.header(inner), dynamic...).check(t, response.StatusCode, headers.wire, body, s)
	} else {
		require.Equal(t, http.StatusOK, response.StatusCode)
		requireLogLeakJSONEq(t, `{"served":true}`, body)
	}
	outer.Close()
	found := append(headers.findings(t, s, response.Header, identity), s.Find("body", body)...)
	found = append(found, logLeakTrailerFindings(s, headers.trailers)...)
	checkLogLeak(t, id, append(found, s.InOutput(capture.Finish())...))
	if variant == "success" {
		checks.success(t, headers.wire, len(recorded))
	}
}

// AuthFetch exposes a synthetic response after signature verification.
// Capture the transport headers before the SDK reduces them to identity.
type logLeakSignedHeaders struct {
	t              *testing.T
	sentinels      *testlog.Sentinels
	path           string
	checkHandshake func(*http.Response, string, string) error
	// fail records a rejected request audit on the test; nil means t.Errorf.
	fail      func(format string, args ...any)
	mu        sync.Mutex
	peerNonce string
	wire      http.Header
	trailers  []http.Header
}

func (h *logLeakSignedHeaders) recordFailure(format string, args ...any) {
	if h.fail != nil {
		h.fail(format, args...)
		return
	}
	h.t.Errorf(format, args...)
}

func (h *logLeakSignedHeaders) wrap(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
		r = r.WithContext(logLeakOuterResponseContext(r.Context(), h.t, h.sentinels))
		setup := r.Method == http.MethodPost && r.URL.Path == logLeakAuthPath
		var nonce, identity string
		var certificateResponse bool
		if setup || r.URL.Path == h.path {
			r.Header = r.Header.Clone()
			r.Header.Set("Referer", "https://client.example/"+h.sentinels.Referer)
		}
		if setup {
			var err error
			certificateResponse, err = auditLogLeakCertificateResponse(r, h.sentinels)
			if err == nil && !certificateResponse {
				nonce, identity, err = auditLogLeakHandshakeRequest(r, h.sentinels)
			}
			if err != nil {
				// Record the failure on the test as well: AuthFetch retries a
				// handshake whose error mentions a missing session, which
				// would otherwise hide a rejected audit behind a clean retry.
				h.recordFailure("setup handshake request audit: %v", err)
				return nil, err
			}
		} else if r.URL.Path == h.path {
			app := r.Clone(r.Context())
			// The SDK adds these seven headers to general messages
			// (auth/transports/simplified_http_transport.go).
			for _, name := range logLeakAuthRequestHeaders {
				app.Header.Del(name)
			}
			// AuthFetch dispatches transport calls on its own goroutine.
			if err := validateLogLeakRequest(app, *h.sentinels); err != nil {
				h.recordFailure("signed request audit: %v", err)
				return nil, err
			}
			r.Body = app.Body
		}
		res, err := base.RoundTrip(r)
		if err != nil || (!setup && r.URL.Path != h.path) {
			return res, err
		}
		if setup && !certificateResponse && h.checkHandshake != nil {
			if err := h.checkHandshake(res, nonce, identity); err != nil {
				return nil, err
			}
		} else {
			// net/http populates trailer values at EOF. AuthFetch exposes a
			// synthetic response, so capture the wire trailers here.
			body, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err != nil {
				return nil, err
			}
			res.Body = io.NopCloser(bytes.NewReader(body))
			if certificateResponse {
				if res.StatusCode != http.StatusOK || len(body) != 0 {
					h.recordFailure("certificate response acknowledgement = %d with %d bytes", res.StatusCode, len(body))
				}
				testlog.Check(h.t, append(h.sentinels.InHeaders(res.Header), h.sentinels.Find("body", string(body))...))
			}
			h.mu.Lock()
			h.trailers = append(h.trailers, res.Trailer.Clone())
			h.mu.Unlock()
		}
		h.mu.Lock()
		if setup && !certificateResponse {
			h.peerNonce = nonce
		} else if !setup {
			h.wire = res.Header.Clone()
		}
		h.mu.Unlock()
		return res, nil
	})
}

var logLeakAuthRequestHeaders = []string{
	brc104.HeaderVersion, brc104.HeaderIdentityKey, brc104.HeaderMessageType,
	brc104.HeaderNonce, brc104.HeaderYourNonce, brc104.HeaderSignature, brc104.HeaderRequestID,
}

func (h *logLeakSignedHeaders) findings(t *testing.T, s testlog.Sentinels, verified http.Header, identity string) []testlog.Finding {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	require.NotEmpty(t, h.wire.Get("X-Bsv-Auth-Signature"))
	require.Equal(t, identity, verified.Get("X-Bsv-Auth-Identity-Key"))
	found := logLeakSignedResponseFindings(s, h.wire, h.peerNonce)
	return append(found, logLeakSignedResponseFindings(s, verified, h.peerNonce)...)
}

func logLeakTrailerFindings(s testlog.Sentinels, trailers []http.Header) []testlog.Finding {
	var found []testlog.Finding
	for _, trailer := range trailers {
		found = append(found, s.InHeaders(trailer)...)
	}
	return found
}

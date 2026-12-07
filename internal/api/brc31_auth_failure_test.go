package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const brc31FixedFailureBody = `{"status":"error","code":"ERR_AUTH_FAILED","description":"Authentication failed"}`

func forgedNonce(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 48)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func forgedGeneral(t *testing.T, method, path, version string) *http.Request {
	t.Helper()
	identity, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(brc104.HeaderVersion, version)
	req.Header.Set(brc104.HeaderMessageType, "general")
	req.Header.Set(brc104.HeaderIdentityKey, identity.PubKey().ToDERHex())
	req.Header.Set(brc104.HeaderNonce, forgedNonce(t))
	req.Header.Set(brc104.HeaderYourNonce, forgedNonce(t))
	req.Header.Set(brc104.HeaderSignature, strings.Repeat("ab", 70))
	req.Header.Set(brc104.HeaderRequestID, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	return req
}

func requireFixedFailure(t *testing.T, rec *httptest.ResponseRecorder, label string) {
	t.Helper()
	body := rec.Body.String()
	if rec.Code != http.StatusUnauthorized || body != brc31FixedFailureBody {
		t.Fatalf("%s: got %d %q, want 401 %q", label, rec.Code, body, brc31FixedFailureBody)
	}
	for _, leak := range []string{"hmac", "nonce", "peer", "internal", "failed to", "canary"} {
		if strings.Contains(strings.ToLower(body), leak) {
			t.Fatalf("%s: body leaks %q: %s", label, leak, body)
		}
	}
	for name := range rec.Header() {
		if strings.HasPrefix(strings.ToLower(name), "x-bsv-auth") {
			t.Fatalf("%s: answer carries %s, which a client would read as a signed reply", label, name)
		}
	}
}

// A general message that names a well-formed session nonce this node never
// issued is answered with the fixed 401, on every route family the auth
// middleware guards: messagebox, operator/admin, member and paid routes.
func TestBRC31ForgedYourNonceGetsFixedUnauthorized(t *testing.T) {
	srv, _ := buildTestServerBRC31(t, nil)
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/sendMessage"},
		{http.MethodPost, "/listMessages"},
		{http.MethodGet, "/admin/settings"},
		{http.MethodPost, "/member/requestForeignGASPNode"},
		{http.MethodGet, "/status"},
		{http.MethodPost, "/broadcast"},
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, forgedGeneral(t, c.method, c.path, "0.1"))
		requireFixedFailure(t, rec, c.method+" "+c.path)
	}
}

// A forged nonce on a handshake message type takes the same fixed answer.
func TestBRC31ForgedNonceOnHandshakeMessageGetsFixedUnauthorized(t *testing.T) {
	srv, _ := buildTestServerBRC31(t, nil)
	identity, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, messageType := range []string{"initialResponse", "certificateRequest", "certificateResponse"} {
		body, _ := json.Marshal(map[string]any{
			"version": "0.1", "messageType": messageType,
			"identityKey":  identity.PubKey().ToDERHex(),
			"initialNonce": forgedNonce(t), "yourNonce": forgedNonce(t),
			"nonce": forgedNonce(t), "signature": strings.Repeat("ab", 70),
			"certificates": []any{}, "requestedCertificates": map[string]any{},
		})
		req := httptest.NewRequest(http.MethodPost, "/.well-known/auth", bytes.NewReader(body))
		req.RemoteAddr = "192.0.2.11:1234"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		requireFixedFailure(t, rec, messageType)
	}
}

// An auth version other than 0.1 is answered in the fixed shape and the
// caller's input is never echoed.
func TestBRC31UnsupportedVersionGetsFixedUnauthorizedWithoutEcho(t *testing.T) {
	srv, _ := buildTestServerBRC31(t, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, forgedGeneral(t, http.MethodPost, "/sendMessage", "9.9-echo-canary"))
	requireFixedFailure(t, rec, "unsupported version")
}

// An honest signed request still succeeds through the wrapper.
func TestBRC31HonestRequestStill200(t *testing.T) {
	srv, _ := buildTestServerBRC31(t, nil)
	_, _, wallet := newKeyWallet(t)
	client := authhttp.New(wallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: srv.Handler()}))
	res, err := client.Fetch(t.Context(), "http://node.test/listMessages", &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: []byte(`{"messageBox":"inbox"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("honest request = %d, want 200", res.StatusCode)
	}
}

// A 5xx the application handler writes, behind real middleware, is untouched:
// unauthenticated and authenticated alike.
func TestBRC31InnerHandlerServerErrorPassesThrough(t *testing.T) {
	_, _, nodeWallet := newKeyWallet(t)
	mw := middleware.NewAuth(nodeWallet, middleware.WithAuthAllowUnauthenticated())
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Inner", "yes")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "inner failure text")
	})
	handler := brc31FixedAuthFailure(mw, inner)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != 500 || rec.Body.String() != "inner failure text" || rec.Header().Get("X-Inner") != "yes" {
		t.Fatalf("unauthenticated inner 500 changed: %d %q", rec.Code, rec.Body.String())
	}

	_, _, wallet := newKeyWallet(t)
	client := authhttp.New(wallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: handler}))
	res, err := client.Fetch(t.Context(), "http://node.test/x", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 500 || string(body) != "inner failure text" {
		t.Fatalf("authenticated inner 500 changed: %d %q", res.StatusCode, body)
	}
}

// swapHandler lets a test replace the server behind a live client, which is a
// node restart as the client sees it.
type swapHandler struct{ current atomic.Pointer[http.Handler] }

func (s *swapHandler) set(h http.Handler) { s.current.Store(&h) }
func (s *swapHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*s.current.Load()).ServeHTTP(w, r)
}

// The stock authhttp client treats the fixed 401 (no x-bsv-auth-version) as a
// lost session and re-handshakes once: after a restart the next request works.
func TestBRC31ClientRecoversAfterServerRestartWithOneRehandshake(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	first, _ := buildTestServerBRC31WithIdentity(t, nodeHex, nodeWallet, nil)
	var handshakes atomic.Int32
	swap := &swapHandler{}
	counting := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/auth" {
				handshakes.Add(1)
			}
			h.ServeHTTP(w, r)
		})
	}
	swap.set(counting(first.Handler()))
	_, _, wallet := newKeyWallet(t)
	client := authhttp.New(wallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: swap}))
	fetch := func() int {
		res, err := client.Fetch(t.Context(), "http://node.test/listMessages", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: []byte(`{"messageBox":"inbox"}`),
		})
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		defer res.Body.Close()
		return res.StatusCode
	}
	if code := fetch(); code != 200 {
		t.Fatalf("first request = %d", code)
	}
	before := handshakes.Load()

	second, _ := buildTestServerBRC31WithIdentity(t, nodeHex, nodeWallet, nil)
	swap.set(counting(second.Handler()))
	if code := fetch(); code != 200 {
		t.Fatalf("request after restart = %d, want 200 after re-handshake", code)
	}
	if got := handshakes.Load() - before; got != 1 {
		t.Fatalf("restart cost %d handshakes, want exactly 1", got)
	}
}

// A server that stops honouring every session after the first success: the
// client re-handshakes once and retries once, then returns the 401. It does not
// loop.
func TestBRC31ClientDoesNotLoopOnPermanentLostSession(t *testing.T) {
	srv, _ := buildTestServerBRC31(t, nil)
	var broken atomic.Bool
	var general, handshakes atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/auth" {
			handshakes.Add(1)
			srv.Handler().ServeHTTP(w, r)
			return
		}
		if !broken.Load() {
			srv.Handler().ServeHTTP(w, r)
			return
		}
		general.Add(1)
		writeBRC31AuthenticationFailed(w, r)
	})
	_, _, wallet := newKeyWallet(t)
	client := authhttp.New(wallet, authhttp.WithHttpClientTransport(adminHandlerTransport{handler: handler}))
	fetch := func() (*http.Response, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		return client.Fetch(ctx, "http://node.test/listMessages", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: []byte(`{"messageBox":"inbox"}`),
		})
	}
	first, err := fetch()
	if err != nil {
		t.Fatal(err)
	}
	_ = first.Body.Close()
	broken.Store(true)
	res, err := fetch()
	if err == nil {
		_ = res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("permanent lost session answered %d, want a clear error or 401", res.StatusCode)
		}
	}
	if g, h := general.Load(), handshakes.Load(); g != 2 || h != 2 {
		t.Fatalf("broken general requests=%d handshakes=%d, want one retry after one re-handshake (2 and 2)", g, h)
	}
}

// A streaming handler on an unauthenticated request can still flush through
// the wrapper.
func TestBRC31WrapperKeepsStreamingHandlersFlushable(t *testing.T) {
	_, _, nodeWallet := newKeyWallet(t)
	mw := middleware.NewAuth(nodeWallet, middleware.WithAuthAllowUnauthenticated())
	flushable := false
	handler := brc31FixedAuthFailure(mw, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := w.(http.Flusher)
		flushable = ok
		_, _ = io.WriteString(w, "data: x\n\n")
		if ok {
			f.Flush()
		}
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream", nil))
	if !flushable || !rec.Flushed {
		t.Fatalf("streaming handler could not flush: flushable=%v flushed=%v", flushable, rec.Flushed)
	}
}

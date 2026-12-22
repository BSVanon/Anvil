package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func TestSidecarUnregisteredParity(t *testing.T) {
	srv := testServer(t)
	check := func() {
		t.Helper()
		handler := srv.Handler()
		for _, method := range []string{"GET", "POST", "OPTIONS"} {
			makeRequest := func(path string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, nil)
				req.Header.Set("Origin", "https://example.test")
				if method == "OPTIONS" {
					req.Header.Set("Access-Control-Request-Method", "GET")
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				return w
			}
			want := makeRequest("/no-such-route")
			for _, path := range []string{"/svc/x", "/svc/", "/svc"} {
				got := makeRequest(path)
				if want.Code != 404 || got.Code != want.Code || got.Body.String() != want.Body.String() ||
					!reflect.DeepEqual(got.Result().Header, want.Result().Header) {
					t.Fatalf("%s %s = %d %v %q, want %d %v %q", method, path,
						got.Code, got.Header(), got.Body, want.Code, want.Header(), want.Body)
				}
			}
		}
	}
	for _, tc := range []struct {
		name, contents string
		wantFiles      []string
		bad            bool
	}{
		{"missing", "", []string{}, false},
		{"zero byte", "", []string{"sidecars.json", "sidecars.json.lock"}, true},
		{"empty array", "[]", []string{"sidecar-state.json", "sidecar-state.json.present", "backup", "sidecars.json.lock"}, false},
		{"malformed", "{", []string{"sidecars.json", "sidecars.json.lock"}, true},
		{"unrelated", `[{"name":"other","upstream":"http://127.0.0.1:1"}]`,
			[]string{"sidecar-state.json", "sidecar-state.json.present", "backup", "sidecars.json.lock"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			registry := sidecar.New(dir, nil)
			if tc.name != "missing" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecars.json"), []byte(tc.contents), 0600))
			}
			if err := registry.Load(); (err != nil) != tc.bad {
				t.Fatalf("Load = %v, want error = %v", err, tc.bad)
			}
			srv.SetSidecars(registry)
			check()
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			names := make([]string, 0, len(files))
			for _, file := range files {
				name := file.Name()
				if strings.HasPrefix(name, "sidecar-v3101-backup-") {
					require.True(t, file.IsDir())
					original, err := os.ReadFile(filepath.Join(dir, name, "sidecars.json"))
					require.NoError(t, err)
					require.Equal(t, tc.contents, string(original))
					name = "backup"
				}
				names = append(names, name)
			}
			require.Equal(t, tc.wantFiles, names)
		})
	}
}

func TestServerStripsSidecarHeadersAtTrustBoundary(t *testing.T) {
	srv := testServer(t)
	srv.Mux().HandleFunc("GET /strip-probe", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Anvil-Authed") != "" || r.Header.Get("X-Anvil-Keep") != "keep" {
			t.Error("adjacent trust boundary behavior changed")
		}
		for key := range r.Header {
			if strings.HasPrefix(strings.ToLower(key), "x-anvil-sidecar-") {
				t.Errorf("client header %q reached registered handler", key)
			}
		}
	})
	req := httptest.NewRequest("GET", "/strip-probe", nil)
	req.Header["x-aNViL-sIDECAR-other"] = []string{"spoofed"}
	req.Header.Set(sidecar.HeaderIdentityKey, "spoofed")
	req.Header.Set("X-Anvil-Authed", "spoofed")
	req.Header.Set("X-Anvil-Keep", "keep")
	srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
}

func TestSidecarRoundTripAndHeaderAllowlists(t *testing.T) {
	received := make(chan *http.Request, 1)
	bodies := make(chan string, 1)
	allowedRequest := map[string]string{
		"Content-Type": "text/plain", "Accept": "text/plain", "Accept-Language": "en",
		"If-None-Match": `"old"`, "If-Modified-Since": http.TimeFormat, "User-Agent": "fixture",
	}
	allowedResponse := map[string]string{
		"Content-Type": "text/plain", "Cache-Control": "max-age=30", "ETag": `"new"`,
		"Last-Modified": http.TimeFormat, "Content-Language": "en", "Content-Disposition": "inline",
	}
	srv, registry, _, _ := sidecarFixture(t, func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
		}
		bodies <- string(body)
		received <- req
		for key, value := range allowedResponse {
			w.Header().Set(key, value)
		}
		w.Header().Set("Set-Cookie", "private=1")
		w.Header().Set("Location", "/different")
		w.Header().Set("X-Internal-Header", "private")
		w.Header().Set("Access-Control-Allow-Origin", "https://example.test")
		w.Header().Add("Connection", "keep-alive, eTaG")
		w.Header().Add("Connection", "CONTENT-LANGUAGE")
		w.WriteHeader(http.StatusTemporaryRedirect)
		io.WriteString(w, "response")
	}, func(e *sidecar.Entry) {
		e.BasePath = "/base/"
		e.Methods = []string{"PATCH"}
	})
	req := httptest.NewRequest("PATCH", "/svc/x/a%20b?x=%2f&x=2", strings.NewReader("payload"))
	for key, value := range allowedRequest {
		req.Header.Set(key, value)
	}
	blocked := []string{
		"Authorization", "Cookie", "X-BSV-Auth-Identity-Key", "X-Anvil-Other", "Accept-Encoding", "X-Unlisted",
	}
	for _, key := range blocked {
		req.Header.Set(key, "private")
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set(sidecar.HeaderIdentityKey, "spoofed")
	req.Header.Set(sidecar.HeaderSignature, "spoofed")
	req.Header.Add("Connection", "keep-alive, aCcEpT-LaNgUaGe")
	req.Header["cOnNeCtIoN"] = []string{"IF-MODIFIED-SINCE"}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusTemporaryRedirect || w.Body.String() != "response" {
		t.Fatalf("forward response = %d %q", w.Code, w.Body)
	}
	for key, value := range allowedResponse {
		if key == "ETag" || key == "Content-Language" {
			continue
		}
		if w.Header().Get(key) != value {
			t.Errorf("response header %s not copied", key)
		}
	}
	for _, key := range []string{"Set-Cookie", "Location", "X-Internal-Header", "Connection", "ETag", "Content-Language"} {
		if w.Header().Get(key) != "" {
			t.Errorf("private response header %s copied", key)
		}
	}
	require.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
	got := <-received
	if got.Method != "PATCH" || got.RequestURI != "/base/a%20b?x=%2f&x=2" || <-bodies != "payload" {
		t.Fatalf("upstream request = %s %s", got.Method, got.RequestURI)
	}
	delete(allowedRequest, "Accept-Language")
	delete(allowedRequest, "If-Modified-Since")
	for key, value := range allowedRequest {
		if got.Header.Get(key) != value {
			t.Errorf("request header %s not copied", key)
		}
	}
	for _, key := range append(blocked, "Connection", "Accept-Language", "If-Modified-Since") {
		if got.Header.Get(key) != "" {
			t.Errorf("client header %s leaked upstream", key)
		}
	}
	if got.Header.Get(sidecar.HeaderIdentityKey) != "unknown" || got.Header.Get(sidecar.HeaderSatoshisPaid) != "0" ||
		got.Header.Get(sidecar.HeaderPaymentAccepted) != "false" || got.Header.Get(sidecar.HeaderPaymentTxid) != "" {
		t.Fatal("unexpected sidecar caller metadata")
	}
	assertSidecarSignature(t, registry, got, "payload")
}

func assertSidecarSignature(t *testing.T, secrets *sidecar.Secrets, got *http.Request, body string) {
	t.Helper()
	timestamp, err := strconv.ParseInt(got.Header.Get(sidecar.HeaderTimestamp), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	id := got.Header.Get(sidecar.HeaderRequestID)
	if raw, err := hex.DecodeString(id); err != nil || len(raw) != 16 {
		t.Fatal("invalid request ID")
	}
	secret, ok := secrets.Secret("x")
	require.True(t, ok)
	fields := sidecar.Fields{
		Method: got.Method, Path: got.URL.EscapedPath(), RawQuery: got.URL.RawQuery,
		Caller: sidecar.Caller{IdentityKey: "unknown"}, RequestID: id,
		Timestamp: timestamp, BodySHA256: sha256.Sum256([]byte(body)),
	}
	if !sidecar.Verify(secret, fields, got.Header.Get(sidecar.HeaderSignature), time.Now(), 0) {
		t.Fatal("upstream signature could not be verified")
	}
}

func TestConfiguredSidecarRoutePolicies(t *testing.T) {
	for _, tc := range []struct {
		name, method, auth string
		price              int64
		want               int
		code               string
	}{
		{"unsupported method", "DELETE", "none", 0, 405, ""},
		// The test server has no node wallet, so no BRC-31 and no payment gate.
		{"brc31 without a node wallet", "GET", "brc31", 0, 503, "ERR_SIDECAR_UNAVAILABLE"},
		{"priced without a payment gate", "GET", "none", 1, 503, "ERR_SIDECAR_PAYMENT_UNAVAILABLE"},
		{"awaiting health", "GET", "none", 0, 503, "ERR_SIDECAR_UNAVAILABLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var handler http.Handler
			var upstream string
			if tc.auth == "brc31" || tc.price > 0 {
				h, _, server, forwarded := sidecarFixture(t, func(w http.ResponseWriter, r *http.Request) {
					t.Error("policy-blocked request reached upstream")
				}, func(e *sidecar.Entry) { e.Auth, e.PriceSats = tc.auth, tc.price })
				handler, upstream = h, server.URL
				defer func() { require.Zero(t, forwarded.Load()) }()
			} else {
				srv := testServer(t)
				r := sidecar.New(t.TempDir(), nil)
				upstream = "http://127.0.0.1:1"
				entry := sidecar.DefaultEntry("x", upstream)
				entry.Auth = tc.auth
				require.NoError(t, r.Add(entry))
				srv.SetSidecars(r)
				handler = srv.Handler()
			}
			req := httptest.NewRequest(tc.method, "/svc/x", nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != tc.want || w.Header().Get("Access-Control-Allow-Origin") != "*" {
				t.Fatalf("response = %d %v %q", w.Code, w.Header(), w.Body)
			}
			if tc.code != "" {
				assertSidecarError(t, w, tc.want, tc.code, upstream)
			}
		})
	}
}

func TestSidecarUsesPublicRateLimiter(t *testing.T) {
	srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.RateLimit = 1 })
	r := sidecar.New(t.TempDir(), nil)
	if err := r.Add(sidecar.DefaultEntry("x", "http://127.0.0.1:1")); err != nil {
		t.Fatal(err)
	}
	srv.SetSidecars(r)
	h := srv.Handler()
	for i := 0; i < 10; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/svc/x", nil))
		if rec.Code != 503 {
			t.Fatalf("request %d = %d", i, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/svc/x", nil))
	if rec.Code != 429 || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("limited response = %d %v", rec.Code, rec.Header())
	}
}

func sidecarFixture(t *testing.T, handler http.HandlerFunc, configure func(*sidecar.Entry)) (http.Handler, *sidecar.Secrets, *httptest.Server, *atomic.Int32) {
	t.Helper()
	var forwards atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		forwards.Add(1)
		handler(w, req)
	}))
	t.Cleanup(upstream.Close)
	dir := t.TempDir()
	registry := sidecar.New(dir, nil)
	entry := sidecar.DefaultEntry("x", upstream.URL)
	entry.Auth = "none"
	if configure != nil {
		configure(&entry)
	}
	if err := registry.Add(entry); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		registry.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, func() bool { return registry.Healthy("x") }, 3*time.Second, 5*time.Millisecond)
	srv := testServer(t)
	srv.SetSidecars(registry)
	return srv.Handler(), sidecar.NewSecrets(dir), upstream, &forwards
}

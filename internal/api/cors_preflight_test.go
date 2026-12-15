package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const corsPreflightTxID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestPreflightIsAnsweredForMethodSpecificRoutes(t *testing.T) {
	srv := testServer(t)
	reference := corsReference(t)
	baseHeaders := []string{
		"authorization", "x-anvil-auth", "x-app-token", "x-bsv-payment",
		"x-bsv-beef", "x-bsv-sender", "x-bsv-nonce", "x-bsv-time", "x-bsv-vout",
	}

	for _, tc := range []struct {
		name    string
		method  string
		path    string
		headers []string
	}{
		{"beef", http.MethodGet, "/tx/" + corsPreflightTxID + "/beef", baseHeaders},
		{"status", http.MethodGet, "/tx/" + corsPreflightTxID + "/status", baseHeaders},
		{"content directory", http.MethodGet, "/content/" + corsPreflightTxID + "_0/index.html", baseHeaders},
		{"broadcast", http.MethodPost, "/broadcast", append(append([]string{}, baseHeaders...), "content-type")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := preflightRequest(tc.method, tc.path, tc.headers)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, r)

			if w.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want %d", w.Code, http.StatusNoContent)
			}
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("Access-Control-Allow-Origin = %q, want *", got)
			}
			if !headerHasToken(w.Header().Get("Access-Control-Allow-Methods"), tc.method) {
				t.Fatalf("Access-Control-Allow-Methods %q does not contain %q", w.Header().Get("Access-Control-Allow-Methods"), tc.method)
			}
			for _, header := range tc.headers {
				if !headerHasToken(w.Header().Get("Access-Control-Allow-Headers"), header) {
					t.Errorf("Access-Control-Allow-Headers %q does not contain %q", w.Header().Get("Access-Control-Allow-Headers"), header)
				}
			}
			for _, header := range []string{"Access-Control-Allow-Headers", "Access-Control-Expose-Headers"} {
				if got := w.Header().Get(header); got != reference.Header().Get(header) {
					t.Errorf("%s = %q, want cors() value %q", header, got, reference.Header().Get(header))
				}
			}
		})
	}
}

func TestPreflightKeepsMuxOptionsRoutes(t *testing.T) {
	srv := testServer(t)
	srv.Mux().HandleFunc("/own-options", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Own-Options", "kept")
	})

	for _, tc := range []struct {
		name   string
		path   string
		status int
		own    bool
	}{
		{"methodless route", "/own-options", http.StatusOK, true},
		{"data route", "/data", http.StatusNoContent, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, preflightRequest(http.MethodPost, tc.path, []string{"content-type"}))
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d", w.Code, tc.status)
			}
			if tc.own && w.Header().Get("X-Own-Options") != "kept" {
				t.Fatalf("own OPTIONS route did not run: header = %q", w.Header().Get("X-Own-Options"))
			}
		})
	}
}

func TestPreflightLeavesUnservedMethodsAndUnknownPaths(t *testing.T) {
	srv := testServer(t)
	for _, tc := range []struct {
		name   string
		method string
		path   string
		status int
	}{
		{"broadcast put", http.MethodPut, "/broadcast", http.StatusMethodNotAllowed},
		{"status delete", http.MethodDelete, "/tx/" + corsPreflightTxID + "/status", http.StatusMethodNotAllowed},
		{"unknown path", http.MethodGet, "/no-such-route", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, preflightRequest(tc.method, tc.path, []string{"content-type"}))
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d", w.Code, tc.status)
			}
		})
	}
}

func TestPreflightPlainOptionsIsUnchanged(t *testing.T) {
	srv := testServer(t)
	r := httptest.NewRequest(http.MethodOptions, "/broadcast", nil)
	r.Header.Set("Origin", "https://example.test")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}
}

func TestPreflightPreservesServeMuxSemantics(t *testing.T) {
	srv := testServer(t)
	srv.Mux().HandleFunc("POST /tree/", func(http.ResponseWriter, *http.Request) {})
	srv.Mux().HandleFunc("GET example.test/hostonly", func(http.ResponseWriter, *http.Request) {})
	srv.Mux().HandleFunc("GET /headonly", func(http.ResponseWriter, *http.Request) {})
	srv.Mux().HandleFunc("OPTIONS /optown", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Own-Options", "kept")
	})

	for _, tc := range []struct {
		name            string
		path            string
		requestedMethod string
		host            string
		wantStatus      int
		wantLocation    string
		wantOwnHeader   string
	}{
		{
			name:            "unclean path keeps mux redirect",
			path:            "/x/../broadcast",
			requestedMethod: http.MethodPost,
			wantStatus:      http.StatusTemporaryRedirect,
			wantLocation:    "/broadcast",
		},
		{
			name:            "missing trailing slash keeps method not allowed",
			path:            "/tree",
			requestedMethod: http.MethodPost,
			wantStatus:      http.StatusMethodNotAllowed,
		},
		{
			name:            "present trailing slash is answered",
			path:            "/tree/",
			requestedMethod: http.MethodPost,
			wantStatus:      http.StatusNoContent,
		},
		{
			name:            "matching host is answered",
			path:            "/hostonly",
			requestedMethod: http.MethodGet,
			host:            "example.test",
			wantStatus:      http.StatusNoContent,
		},
		{
			name:            "other host keeps not found",
			path:            "/hostonly",
			requestedMethod: http.MethodGet,
			host:            "other.test",
			wantStatus:      http.StatusNotFound,
		},
		{
			name:            "head is served by get pattern",
			path:            "/headonly",
			requestedMethod: http.MethodHead,
			wantStatus:      http.StatusNoContent,
		},
		{
			name:            "lowercase method keeps method not allowed",
			path:            "/headonly",
			requestedMethod: "get",
			wantStatus:      http.StatusMethodNotAllowed,
		},
		{
			name:       "empty requested method keeps plain options",
			path:       "/broadcast",
			wantStatus: http.StatusMethodNotAllowed,
		},
		{
			name:            "explicit options route keeps own answer",
			path:            "/optown",
			requestedMethod: http.MethodPost,
			wantStatus:      http.StatusOK,
			wantOwnHeader:   "kept",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := preflightRequest(tc.requestedMethod, tc.path, nil)
			if tc.host != "" {
				r.Host = tc.host
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, r)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if got := w.Header().Get("Location"); got != tc.wantLocation {
				t.Fatalf("Location = %q, want %q", got, tc.wantLocation)
			}
			if got := w.Header().Get("X-Own-Options"); got != tc.wantOwnHeader {
				t.Fatalf("X-Own-Options = %q, want %q", got, tc.wantOwnHeader)
			}
		})
	}
}

func TestCorsRealRequestsKeepAllowOrigin(t *testing.T) {
	srv := testServer(t)
	for _, tc := range []struct {
		name   string
		method string
		path   string
	}{
		{"status", http.MethodGet, "/tx/" + corsPreflightTxID + "/status"},
		{"broadcast", http.MethodPost, "/broadcast"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Header.Set("Origin", "https://example.test")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, r)
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("Access-Control-Allow-Origin = %q, want *", got)
			}
			if tc.method == http.MethodPost && w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
				t.Fatalf("broadcast status = %d, want 401 or 403", w.Code)
			}
		})
	}
}

func corsReference(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	cors(func(http.ResponseWriter, *http.Request) {})(w, httptest.NewRequest(http.MethodOptions, "/", nil))
	return w
}

func preflightRequest(method, path string, headers []string) *http.Request {
	r := httptest.NewRequest(http.MethodOptions, path, nil)
	r.Header.Set("Origin", "https://example.test")
	r.Header.Set("Access-Control-Request-Method", method)
	r.Header.Set("Access-Control-Request-Headers", strings.Join(headers, ", "))
	return r
}

func headerHasToken(value, token string) bool {
	for _, candidate := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(candidate), token) {
			return true
		}
	}
	return false
}

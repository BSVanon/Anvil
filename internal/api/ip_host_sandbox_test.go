package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
)

const expectedIPHostSandbox = "sandbox allow-scripts allow-forms allow-popups allow-popups-to-escape-sandbox allow-downloads allow-modals"

func TestIPHostSandboxContent(t *testing.T) {
	txid, raw := goldenTx(goldenOrd("text/plain", "content"))
	origin := txid + "_0"
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.GatewayAPIIPs = []string{"198.51.100.10", "2001:db8::a"}
		cfg.IsolatedHost = isolatedTestParent
		cfg.P2PTxSource = goldenRaw{txid: raw}
	})

	for _, host := range []string{
		"198.51.100.10", "198.51.100.10:443", "198.51.100.10.",
		"[2001:db8::a]", "[2001:DB8::A]:443",
	} {
		t.Run(host, func(t *testing.T) {
			for _, tc := range []struct {
				method, pointer string
				status          int
			}{
				{http.MethodGet, origin, http.StatusOK},
				{http.MethodHead, origin, http.StatusOK},
				{http.MethodGet, txid + "_1", http.StatusNotFound},
			} {
				rec := isolatedRequest(srv, tc.method, host, "/content/"+tc.pointer, nil)
				checkIPHostSandboxResponse(t, rec, tc.status, expectedIPHostSandbox)
			}
		})
	}

	t.Run("content redirect", func(t *testing.T) {
		navigation := map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
		rec := isolatedRequest(srv, http.MethodGet, "198.51.100.10", "/content/"+origin, navigation)
		checkIPHostSandboxResponse(t, rec, http.StatusFound, expectedIPHostSandbox)
	})

	t.Run("other hosts", func(t *testing.T) {
		for _, host := range []string{
			"node.example", isolatedTestLabel(t, origin) + "." + isolatedTestParent,
			"127.0.0.1", "[::1]", "198.51.100.11",
			"[::ffff:198.51.100.10]:443", "[::ffff:198.51.100.10%eth0]:443",
		} {
			t.Run(host, func(t *testing.T) {
				rec := isolatedRequest(srv, http.MethodGet, host, "/content/"+origin, nil)
				checkIPHostSandboxResponse(t, rec, http.StatusOK)
			})
		}
	})
}

func TestIPHostSandboxAgreesWithRouter(t *testing.T) {
	ips := gateway.NewAPIIPSet([]string{"198.51.100.10", "2001:db8::a"})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	router := &gateway.Router{API: next, APIIPs: ips}
	sandbox := ipHostSandbox(next, ips)
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"198.51.100.10", true},
		{"198.51.100.10:443", true},
		{"198.51.100.10.", true},
		{"[2001:db8::a]", true},
		{"[2001:DB8::A]:443", true},
		{"[2001:db8::a.]", true},
		{"[2001:db8::a.]:443", true},
		{"[2001:db8::a].", false},
		{"[2001:db8::a%eth0]:443", false},
		{"[::ffff:198.51.100.10]:443", false},
		{"[::ffff:198.51.100.10%eth0]:443", false},
		{"198.51.100.11", false},
		{"node.example", false},
		{"", false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/content/page", nil)
			req.Host = tc.host
			routed, direct := httptest.NewRecorder(), httptest.NewRecorder()
			router.ServeHTTP(routed, req)
			sandbox.ServeHTTP(direct, req)
			matched := routed.Code == http.StatusOK
			resp := direct.Result()
			defer resp.Body.Close()
			sandboxed := resp.Header.Get("Content-Security-Policy") == expectedIPHostSandbox
			if matched != tc.want || sandboxed != matched {
				t.Fatalf("router matched = %t, API sandboxed = %t, want both %t", matched, sandboxed, tc.want)
			}
		})
	}
}

func TestIPHostSandboxRedirectTargets(t *testing.T) {
	txid, raw := goldenTx(goldenOrd("text/plain", "content"))
	origin := txid + "_0"
	const host = "198.51.100.10"
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.GatewayAPIIPs = []string{host}
		cfg.ExplorerOrigin = origin
		cfg.P2PTxSource = goldenRaw{txid: raw}
	})
	seedRedirectListing(t, srv, "x", origin)

	checkIPHostSandboxResponse(t, isolatedRequest(srv, http.MethodGet, host, "/status", nil), http.StatusOK)
	for _, path := range []string{"/app/x", "/explorer"} {
		t.Run(path, func(t *testing.T) {
			redirect := isolatedRequest(srv, http.MethodGet, host, path, nil)
			checkIPHostSandboxResponse(t, redirect, http.StatusFound)
			target := redirect.Header().Get("Location")
			if target != "/content/"+origin {
				t.Fatalf("Location = %q, want /content/%s", target, origin)
			}
			rec := isolatedRequest(srv, http.MethodGet, host, target, nil)
			checkIPHostSandboxResponse(t, rec, http.StatusOK, expectedIPHostSandbox)
		})
	}
}

func TestIPHostSandboxCombinesPolicies(t *testing.T) {
	const host = "198.51.100.10"
	const downstreamPolicy = "default-src 'none'"
	modtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	handler := ipHostSandbox(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", downstreamPolicy)
		http.ServeContent(w, r, "page.html", modtime, strings.NewReader("<h1>Content</h1>"))
	}), gateway.NewAPIIPSet([]string{host}))

	for _, tc := range []struct {
		name, header, value string
		status              int
	}{
		{"full", "", "", http.StatusOK},
		{"range", "Range", "bytes=0-2", http.StatusPartialContent},
		{"not modified", "If-Modified-Since", modtime.Format(http.TimeFormat), http.StatusNotModified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/content/page", nil)
			req.Host = host
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			checkIPHostSandboxResponse(t, rec, tc.status, downstreamPolicy, expectedIPHostSandbox)
		})
	}
}

func TestIPHostSandboxEmptyList(t *testing.T) {
	next := http.NewServeMux()
	if got := ipHostSandbox(next, nil); got != next {
		t.Fatal("an empty IP list should return the original handler")
	}
	txid, raw := goldenTx(goldenOrd("text/plain", "content"))
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.P2PTxSource = goldenRaw{txid: raw}
	})
	rec := isolatedRequest(srv, http.MethodGet, "198.51.100.10", "/content/"+txid+"_0", nil)
	checkIPHostSandboxResponse(t, rec, http.StatusOK)
}

func TestIPHostSandboxFlushBeforeWrite(t *testing.T) {
	const host = "198.51.100.10"
	const downstreamPolicy = "default-src 'none'"
	for _, tc := range []struct {
		name string
		wrap func(http.HandlerFunc) http.HandlerFunc
	}{
		{"direct", func(h http.HandlerFunc) http.HandlerFunc { return h }},
		{"credential cache", credentialDependentRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := tc.wrap(func(w http.ResponseWriter, _ *http.Request) {
				if _, ok := w.(http.Flusher); !ok {
					t.Fatal("writer does not expose http.Flusher")
				}
				w.Header().Set("Content-Security-Policy", downstreamPolicy)
				w.(http.Flusher).Flush()
			})
			req := httptest.NewRequest(http.MethodGet, "https://"+host+"/content/page", nil)
			rec := httptest.NewRecorder()
			ipHostSandbox(next, gateway.NewAPIIPSet([]string{host})).ServeHTTP(rec, req)
			if !rec.Flushed {
				t.Error("flush did not reach the underlying writer")
			}
			checkIPHostSandboxResponse(t, rec, http.StatusOK, downstreamPolicy, expectedIPHostSandbox)
			if tc.name == "credential cache" && rec.Header().Get("Cache-Control") != "private, no-store" {
				t.Error("flush omitted the credential cache policy")
			}
		})
	}
}

func TestIPHostSandboxUnsupportedFlush(t *testing.T) {
	const host = "198.51.100.10"
	const downstreamPolicy = "default-src 'none'"
	for _, tc := range []struct {
		name string
		wrap func(http.ResponseWriter) http.ResponseWriter
	}{
		{"no flush method", func(w http.ResponseWriter) http.ResponseWriter {
			return struct{ http.ResponseWriter }{w}
		}},
		{"flush reports unsupported", func(w http.ResponseWriter) http.ResponseWriter {
			return unsupportedSandboxFlushWriter{w}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := http.NewResponseController(w).Flush(); !errors.Is(err, http.ErrNotSupported) {
					t.Errorf("Flush() = %v, want http.ErrNotSupported", err)
				}
				if got := w.Header().Get("Content-Security-Policy"); got != "" {
					t.Errorf("unsupported flush added a policy: %q", got)
				}
				w.Header().Set("Content-Security-Policy", downstreamPolicy)
				w.WriteHeader(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, "https://"+host+"/content/page", nil)
			rec := httptest.NewRecorder()
			ipHostSandbox(next, gateway.NewAPIIPSet([]string{host})).ServeHTTP(tc.wrap(rec), req)
			if rec.Flushed {
				t.Error("flush reached the recorder through a writer that does not support flushing")
			}
			checkIPHostSandboxResponse(t, rec, http.StatusOK, downstreamPolicy, expectedIPHostSandbox)
		})
	}
}

type unsupportedSandboxFlushWriter struct{ http.ResponseWriter }

func (unsupportedSandboxFlushWriter) FlushError() error { return http.ErrNotSupported }

func checkIPHostSandboxResponse(t *testing.T, rec *httptest.ResponseRecorder, status int, policies ...string) {
	t.Helper()
	resp := rec.Result()
	defer resp.Body.Close()
	if resp.StatusCode != status {
		t.Fatalf("HTTP status = %d, want %d. Body: %q", resp.StatusCode, status, rec.Body.String())
	}
	if got := resp.Header.Values("Content-Security-Policy"); !slices.Equal(got, policies) {
		t.Fatalf("Content-Security-Policy = %q, want %q", got, policies)
	}
}

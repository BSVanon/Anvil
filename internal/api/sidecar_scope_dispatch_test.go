package api

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

func TestScopedRejectsMuxGeneratedRedirects(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(srv.Close)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "all", testSidecarScopes, nil)
	requireScopedDenial(t, f.call(t, caller, "POST", "/subdir/../data", nil))

	// An exact /topics mount normally takes precedence over the wildcard
	// below. Exercise ServeMux's slash redirect with that route by itself.
	other := NewServer(ServerConfig{})
	t.Cleanup(other.Close)
	other.mux = http.NewServeMux()
	other.mux.Handle("GET /topics/{topic...}", http.NotFoundHandler())
	redirectControl := newScopedFixture(t, other, 0)
	reader := redirectControl.add(t, "reader", []string{sidecar.ScopePrivateRead}, nil)
	requireScopedDenial(t, redirectControl.call(t, reader, "GET", "/topics", nil))
}

func TestScopedMarkerRequiresTheActualMatchedPattern(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(srv.Close)
	srv.mux = http.NewServeMux()
	srv.mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		if scope := scopedCallScope(r); scope != sidecar.ScopePrivateRead {
			t.Errorf("actual mux match scope = %q", scope)
		}
		r.Pattern = "GET /data" // Another pattern granting the same scope.
		if s := scopedCallScope(r); s != "" || srv.isAuthed(r) {
			t.Errorf("different served pattern retained authorization %q", s)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "reader", []string{sidecar.ScopePrivateRead}, nil)
	require.Equal(t, http.StatusNoContent, f.call(t, caller, "GET", "/stats", nil).status)
}

func TestScopedOverlayTopicSelectionIsSignedAndHeadersAreStripped(t *testing.T) {
	srv := testServer(t)
	t.Cleanup(srv.Close)
	seen := make(chan http.Header, 2)
	wrap := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			seen <- r.Header.Clone()
			next(w, r)
		}
	}
	(&v3engine.Handlers{}).Register(srv.Mux(), wrap)
	(&legacyshim.Shim{}).Register(srv.Mux(), wrap)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "overlay", []string{sidecar.ScopeOverlaySubmit}, nil)
	for _, path := range []string{"/submit", "/overlay/submit"} {
		stamp := time.Now()
		submit := func(topic string) *http.Request {
			r := f.request(t, "POST", path, nil)
			r.Header.Set("Content-Type", "application/octet-stream")
			r.Header.Set("X-Topics", `["`+topic+`"]`)
			f.sign(r, caller, nil, stamp)
			r.Header.Set("X-Anvil-Auth", "test-token")
			r.Header.Set("X-Unlisted", "strip")
			return r
		}
		first := submit("first")
		f.sequence-- // Keep every signed field except topic selection identical.
		second := submit("second")
		require.NotEqual(t, first.Header.Get(sidecar.HeaderSignature), second.Header.Get(sidecar.HeaderSignature))
		tampered := first.Clone(first.Context())
		tampered.Header.Set("X-Topics", second.Header.Get("X-Topics"))
		requireScopedDenial(t, f.send(t, tampered))
		require.Empty(t, seen)
		require.Equal(t, http.StatusBadRequest, f.send(t, second).status) // The signed empty transaction reaches validation.
		require.Equal(t, http.Header{"Content-Type": {"application/octet-stream"}, "X-Topics": {`["second"]`}}, <-seen)
	}
}

func TestScopedRouteBodyCaps(t *testing.T) {
	srv := NewServer(ServerConfig{Admin: AdminConfig{TxFolderMaxBytes: 48 << 20}})
	t.Cleanup(srv.Close)
	for pattern, spec := range sidecarRoutes {
		var want int64
		switch pattern {
		case "POST /data", "PUT /admin/topics/{manager}", "DELETE /admin/topics/{manager}", "DELETE /admin/topic-rules",
			"POST /mempool/watch", "DELETE /mempool/watch":
			want = 64 << 10
		case "/submit":
			want = 2 << 20
		case "POST /overlay/submit":
			want = 3 << 20
		case "POST /broadcast":
			want = 10 << 20
		case "POST /admin/tx", "PUT /admin/tx/{txid}":
			want = 32 << 20
		default:
			if strings.HasPrefix(pattern, "POST ") || strings.HasPrefix(pattern, "PUT ") || strings.HasPrefix(pattern, "DELETE ") {
				want = 1 << 20
			}
		}
		require.Equal(t, want, srv.scopedRouteBodyLimit(pattern, spec.maxBody, 2<<20, 3<<20), pattern)
	}
}

type scopedSiteTXT string

func (txt scopedSiteTXT) LookupTXT(context.Context, string) ([]string, error) {
	return []string{"ordfs=" + string(txt)}, nil
}

type scopedSiteContent struct{}

func (scopedSiteContent) Inscription(context.Context, string, int) ([]byte, string, error) {
	return []byte("site content"), "text/plain", nil
}

func TestScopedMarkerDoesNotAuthorizeNonMuxDispatchers(t *testing.T) {
	_, identity, wallet := newKeyWallet(t)
	certRegistration := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scopedCallScope(r) != "" {
			t.Error("certificate registration received scoped authority")
		}
		w.WriteHeader(http.StatusForbidden)
	})
	srv := NewServer(ServerConfig{Wallet: wallet, IdentityPub: identity,
		CertificateGate: CertificateAdmission{Registration: certRegistration}})
	t.Cleanup(srv.Close)
	markers := make(chan scopedCallMarker, 1)
	srv.Mux().HandleFunc("/submit", func(w http.ResponseWriter, r *http.Request) {
		markers <- r.Context().Value(sidecarCallKey{}).(scopedCallMarker)
		w.WriteHeader(http.StatusNoContent)
	})
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "all", testSidecarScopes, nil)
	require.Equal(t, http.StatusNoContent, f.call(t, caller, "POST", "/submit", nil).status)
	marker := <-markers
	require.True(t, marker.grant.Valid(sidecar.ScopeOverlaySubmit))

	// These dispatchers run outside the mux where the scope was granted.
	// Requests with the control marker must get no authority at their
	// independent route or host admission checks.
	const siteHost = "site.invalid"
	origin := strings.Repeat("a", 64) + "_0"
	outside := strings.Repeat("b", 64) + "_0"
	sites := filepath.Join(t.TempDir(), "sites")
	require.NoError(t, os.WriteFile(sites, []byte("domain "+siteHost+"\n"), 0600))
	policy := gateway.NewPolicy(gateway.NewAllowlist(sites, "", srv.logger),
		gateway.NewResolver(gateway.ResolverConfig{Lookup: scopedSiteTXT(origin)}))
	admitted, ok := policy.Allowed(t.Context(), siteHost)
	require.True(t, ok)
	require.Equal(t, origin, admitted)
	site := gateway.NewSiteHandler(gateway.SiteHandlerConfig{Policy: policy, Content: scopedSiteContent{}})
	router := &gateway.Router{
		APIHost: "api.invalid", API: srv.Handler(), Sites: site,
		Mesh: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if scopedCallScope(r) != "" {
				t.Error("TLS mesh received scoped authority")
			}
			w.WriteHeader(http.StatusUnauthorized)
		}),
	}
	for _, test := range []struct {
		dispatcher, method, host, path string
		status                         int
	}{
		{"gateway host router", "GET", "unknown.invalid", "/submit", http.StatusNotFound},
		{"site-host content", "GET", siteHost, "/content/" + origin, http.StatusOK},
		{"site-host out-of-scope content", "GET", siteHost, "/content/" + outside, http.StatusNotFound},
		{"site-host path", "GET", siteHost, "/", http.StatusOK},
		{"TLS mesh", "GET", "api.invalid", "/mesh", http.StatusUnauthorized},
		{"certificate route", "POST", "api.invalid", "/gateway/sites", http.StatusForbidden},
	} {
		t.Run(test.dispatcher, func(t *testing.T) {
			r := httptest.NewRequest(test.method, "https://"+test.host+test.path, nil)
			r.TLS = &tls.ConnectionState{ServerName: test.host}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sidecarCallKey{}, marker)))
			require.Equal(t, test.status, w.Code)
			if test.host == siteHost {
				require.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
				if test.status == http.StatusOK {
					require.Equal(t, "site content", w.Body.String())
				}
				ordinary := httptest.NewRecorder()
				router.ServeHTTP(ordinary, r)
				require.Equal(t, ordinary.Code, w.Code)
				require.Equal(t, ordinary.Header(), w.Header())
				require.Equal(t, ordinary.Body.String(), w.Body.String())
			}
			if test.path != "/submit" {
				control := f.request(t, test.method, test.path, nil)
				control.Host = test.host
				f.sign(control, caller, nil, time.Now())
				requireScopedDenial(t, f.send(t, control))
			}
		})
	}
}

func TestSidecarServerWideOptionsAuditsOnlyWithActiveScopes(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(srv.Close)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "caller", nil, []string{"chain.tip"})
	request := func() *http.Request {
		r := f.request(t, http.MethodOptions, "/", nil)
		r.URL.Path = "*"
		require.Equal(t, "*", r.URL.RequestURI())
		return r
	}
	checkLegacy := func() {
		reply := f.send(t, request())
		require.Equal(t, http.StatusOK, reply.status)
		require.Empty(t, reply.body)
		require.Equal(t, "0", reply.header.Get("Content-Length"))
		require.Empty(t, reply.header.Get("Content-Type"))
	}
	checkLegacy()
	require.NotContains(t, f.logs.String(), "sidecar scoped call")
	caller.entry.Scopes = []string{sidecar.ScopePublish}
	require.NoError(t, f.Set(caller.entry))
	r := request()
	f.sign(r, caller, nil, time.Now())
	requireScopedDenial(t, f.send(t, r))
	require.Contains(t, f.logs.String(), `method=OPTIONS route="" status=401 stream=""`)
	caller.entry.Scopes = nil
	require.NoError(t, f.Set(caller.entry))
	checkLegacy()
	require.Equal(t, 1, strings.Count(f.logs.String(), "sidecar scoped call"))
}

func TestScopedCallsCannotReachSidecarBillingOrForwarding(t *testing.T) {
	srv := testServerWithPaymentGate(t, 100)
	t.Cleanup(srv.Close)
	ensureAcceptingARCClient(t, srv.paymentGate)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "all", testSidecarScopes, nil)
	stub := newSidecarStub(t, nil)
	entry := sidecar.DefaultEntry("x", stub.server.URL)
	entry.Auth, entry.PriceSats = "none", 7
	require.NoError(t, f.Add(entry))
	startSidecarRegistry(t, f.Registry)

	const path = "/svc/x/resource"
	public := httptest.NewRecorder()
	srv.Handler().ServeHTTP(public, httptest.NewRequest("POST", path, nil))
	require.Equal(t, http.StatusPaymentRequired, public.Code, public.Body.String())
	requireScopedDenial(t, f.call(t, caller, "POST", path, nil))

	// Defense in depth at the service dispatcher if a future route
	// erroneously tries to forward a request carrying the marker.
	marked := httptest.NewRequest("POST", path, nil)
	marked = marked.WithContext(context.WithValue(marked.Context(), sidecarCallKey{}, scopedCallMarker{}))
	refused := httptest.NewRecorder()
	srv.Handler().ServeHTTP(refused, marked)
	require.Equal(t, http.StatusUnauthorized, refused.Code)
	require.Empty(t, stub.recorded())
}

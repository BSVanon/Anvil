package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

type logLeakSiteTXT struct {
	host, origin, asked string
	calls               int
	err                 error
}

func (dns *logLeakSiteTXT) LookupTXT(_ context.Context, host string) ([]string, error) {
	dns.calls++
	dns.asked = host
	if host != dns.host {
		return nil, fmt.Errorf("unexpected TXT question %q", host)
	}
	if dns.err != nil {
		return nil, dns.err
	}
	return []string{"ordfs=" + dns.origin}, nil
}

func logLeakAdminSiteReload(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	srv.authToken = s.Form
	path := filepath.Join(t.TempDir(), "sites.conf")
	srv.admin.cfg.OperatorSitesFile = path
	domain := s.Path + ".example.org"
	dns := &logLeakSiteTXT{host: "_ordfs." + domain, origin: s.TxID + "_0"}
	if variant == "helper error" {
		dns.err = errors.New(s.Upstream)
	}
	allow := gateway.NewAllowlistWithSources("", path, "", "api.example.org", nil)
	policy := gateway.NewPolicy(allow, gateway.NewResolver(gateway.ResolverConfig{Lookup: dns}))
	var resolved []string
	srv.SetAdminSiteReload(func() {
		allow.Reload()
		// Run the follower's refresh against the newly loaded snapshot.
		resolved, _, _ = policy.PinnedTrackedOriginsFor(t.Context(), allow.Snapshot(), 1)
	})
	return logLeakPathCase{
		target: "/admin/sites?probe=" + s.Query,
		body:   fmt.Sprintf(`{"kind":"domain","value":%q}`, domain),
		status: http.StatusCreated, calls: 1,
		successValues: map[string]string{"value": domain},
		headers:       http.Header{"Authorization": {"Bearer " + s.Form}},
		wantJSON:      fmt.Sprintf(`{"kind":"domain","value":%q,"source":"overlay","pin":"","resolution_status":"","resolved_outpoint":""}`, domain),
		check: func(t *testing.T, _ *httptest.ResponseRecorder) {
			require.Equal(t, dns.host, dns.asked)
			if variant == "success" {
				require.Equal(t, []string{dns.origin}, resolved)
			} else {
				require.Empty(t, resolved)
			}
		},
	}, &dns.calls
}

func logLeakAdminSitePin(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	srv.authToken = s.Form
	path := filepath.Join(t.TempDir(), "sites.conf")
	srv.admin.cfg.OperatorSitesFile = path
	domain := s.Path + ".example.org"
	require.NoError(t, sitesfile.Add(path, sitesfile.Entry{Kind: "domain", Value: domain}, "api.example.org"))
	dns := &logLeakSiteTXT{host: "_ordfs." + domain, origin: s.TxID + "_0"}
	if variant == "helper error" {
		dns.err = errors.New(s.Upstream)
	}
	allow := gateway.NewAllowlistWithSources("", path, "", "api.example.org", nil)
	require.True(t, allow.Snapshot().HasDomain(domain))
	// The configured domain has a cold TXT cache. The reload wakes the
	// follower, whose refresh resolves tracked origins from the new snapshot.
	policy := gateway.NewPolicy(allow, gateway.NewResolver(gateway.ResolverConfig{Lookup: dns}))
	var origins []string
	var pins map[string]sitesfile.Pin
	srv.SetAdminSiteReload(func() {
		allow.Reload()
		origins, pins, _ = policy.PinnedTrackedOriginsFor(t.Context(), allow.Snapshot(), 1)
	})
	require.Zero(t, dns.calls)
	const sequence = 17315648
	pin := fmt.Sprintf("pin-seq %d", sequence)
	s.RegisterExact("pin sequence", fmt.Sprint(sequence))
	return logLeakPathCase{
		target: "/admin/sites/" + domain + "/pin?probe=" + s.Query,
		body:   fmt.Sprintf(`{"seq":%d}`, sequence),
		status: http.StatusOK, calls: 1,
		successValues: map[string]string{"value": domain, "pin": pin},
		headers:       http.Header{"Authorization": {"Bearer " + s.Form}},
		wantJSON:      fmt.Sprintf(`{"kind":"domain","value":%q,"source":"overlay","pin":%q,"resolution_status":"unresolved","resolved_outpoint":""}`, domain, pin),
		check: func(t *testing.T, _ *httptest.ResponseRecorder) {
			require.Equal(t, dns.host, dns.asked)
			require.Equal(t, pin, allow.Snapshot().DomainPin(domain).String())
			if variant == "success" {
				require.Equal(t, []string{dns.origin}, origins)
				require.Equal(t, allow.Snapshot().DomainPin(domain), pins[dns.origin])
			} else {
				require.Empty(t, origins)
			}
		},
	}, &dns.calls
}

var logLeakSidecarWriteFields = []string{"name"}

func logLeakAdminSidecarHealth(method string) logLeakCountedProbe {
	return func(t *testing.T, checks *logLeakProbeChecks) {
		for _, variant := range []string{"success", "helper error"} {
			checks.runStep(t, variant, variant != "success", func(t *testing.T) { logLeakAdminSidecarHealthCase(t, method, variant, checks) })
		}
	}
}

func logLeakAdminSidecarHealthCase(t *testing.T, method, variant string, checks *logLeakProbeChecks) {
	t.Helper()
	pattern, target := method+" /admin/sidecars", "/admin/sidecars"
	if method == http.MethodPut {
		pattern += "/{name}"
	}
	id := "GT-7/" + pattern + "/" + variant
	s := testlog.For(id)
	capture := testlog.Start(t)
	name := s.Form
	initial := sidecarStreamWorker(t, http.NotFound)
	registry, _ := runSidecarRegistry(t, initial.URL, func(entry *sidecar.Entry) {
		if method == http.MethodPut {
			entry.Name = name
		}
	})
	if method == http.MethodPut {
		target += "/" + name
	}
	healthPath := "/" + s.Path
	var visits atomic.Int32
	worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != healthPath {
			t.Errorf("unexpected health request %s %s", r.Method, r.URL.Path)
		}
		visits.Add(1)
		if variant == "helper error" {
			http.Error(w, s.Body, http.StatusBadGateway)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	})
	s.Upstream = worker.URL
	entry := sidecar.DefaultEntry(name, worker.URL)
	entry.HealthPath = healthPath
	entry.BasePath = "/" + s.Referer
	entry.Description = s.Body
	entry.PriceSats = 613817
	entry.TimeoutSecs = 73
	entry.MaxBodyBytes = 1371907
	entry.MaxResponseBytes = 4197931
	entry.MaxConcurrent = 263
	for field, value := range map[string]int64{
		"price_sats": entry.PriceSats, "timeout_secs": int64(entry.TimeoutSecs),
		"max_body_bytes": entry.MaxBodyBytes, "max_response_bytes": entry.MaxResponseBytes,
		"max_concurrent": int64(entry.MaxConcurrent),
	} {
		s.RegisterExact(field, fmt.Sprint(value))
	}
	payload, err := json.Marshal(entry)
	require.NoError(t, err)
	srv := testServer(t)
	defer srv.Close()
	srv.SetSidecars(registry)
	req := httptest.NewRequestWithContext(t.Context(), method, target+"?probe="+s.Query, bytes.NewReader(payload))
	setLogLeakHeaders(req, s)
	srv.authToken = s.Form
	req.Header.Set("Authorization", "Bearer "+s.Form)
	w := httptest.NewRecorder()
	auditLogLeakRequest(t, req, &s)
	srv.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	requireLogLeakRecorderJSON(t, w, fmt.Sprintf(`{"name":%q}`, name))
	saved, ok := registry.Get(name)
	require.True(t, ok)
	savedJSON, err := json.Marshal(saved)
	require.NoError(t, err)
	require.JSONEq(t, string(payload), string(savedJSON))
	require.Eventually(t, func() bool {
		status, ok := registry.Status(name)
		return ok && !status.LastChecked.IsZero() && visits.Load() > 0
	}, 3*time.Second, 5*time.Millisecond, "registry health check did not complete")
	require.EqualValues(t, 1, visits.Load())
	require.Equal(t, variant == "success", registry.Healthy(name))
	checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, w, logLeakSidecarWriteFields))
	if variant == "success" {
		checks.success(t, w.Result().Header, int(visits.Load()))
	}
}

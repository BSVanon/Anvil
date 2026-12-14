package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

type stubSiteScopeReporter struct {
	report gateway.ScopeReport
	err    error
	wait   time.Duration
}

func (s *stubSiteScopeReporter) ScopeReport(_ context.Context, _ sitesfile.Entry, wait time.Duration) (gateway.ScopeReport, error) {
	s.wait = wait
	return s.report, s.err
}

func testSiteScopeReport() gateway.ScopeReport {
	return gateway.ScopeReport{
		Entry: "scope.example", Kind: "domain", Origin: strings.Repeat("1", 64) + "_0", Latest: strings.Repeat("2", 64) + "_1",
		Versions: []string{strings.Repeat("1", 64) + "_0", strings.Repeat("2", 64) + "_1"},
		Scope: gateway.ScopeReportScope{State: "complete", TruncatedBy: []string{}, Total: 5, Outpoints: []string{
			strings.Repeat("1", 64) + "_0", strings.Repeat("2", 64) + "_0", strings.Repeat("3", 64) + "_0", strings.Repeat("4", 64) + "_0", strings.Repeat("5", 64) + "_0",
		}},
		Limits:  gateway.ScopeReportLimits{MaxDepth: 4, MaxOutpoints: 2000, MaxBytes: 32 << 20, Source: "node"},
		SiteMap: gateway.ScopeReportSiteMap{Present: true, Valid: true, Entries: 3},
	}
}

func TestAdminSiteScopeReportsSiteMapBlock(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token"})
	srv.SetGatewayScopeReporter(&stubSiteScopeReporter{report: testSiteScopeReport()})
	srv.SetGatewayScopeReportWait(time.Millisecond)
	response := tokenAdminRequest(srv, http.MethodGet, "/admin/sites/scope.example/scope", "token", "")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.Code, response.Body.String())
	}
	var body struct {
		SiteMap *gateway.ScopeReportSiteMap `json:"site_map"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.SiteMap == nil || *body.SiteMap != (gateway.ScopeReportSiteMap{Present: true, Valid: true, Entries: 3}) {
		t.Fatalf("site_map = %#v", body.SiteMap)
	}
}

func TestAdminSiteScopePagingAndErrors(t *testing.T) {
	reporter := &stubSiteScopeReporter{report: testSiteScopeReport()}
	srv := NewServer(ServerConfig{AuthToken: "token"})
	srv.SetGatewayScopeReporter(reporter)
	srv.SetGatewayScopeReportWait(time.Millisecond)

	unauthenticated := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, "/admin/sites/scope.example/scope", nil))
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d", unauthenticated.Code)
	}

	var page struct {
		Scope struct {
			Outpoints []string `json:"outpoints"`
			Next      string   `json:"next"`
			Total     int      `json:"total"`
		} `json:"scope"`
	}
	var outpoints []string
	next := ""
	for requests := 0; ; requests++ {
		if requests == len(reporter.report.Scope.Outpoints) {
			t.Fatal("scope cursor did not finish")
		}
		path := "/admin/sites/scope.example/scope?limit=2"
		if next != "" {
			path += "&after=" + next
		}
		response := tokenAdminRequest(srv, http.MethodGet, path, "token", "")
		if response.Code != http.StatusOK {
			t.Fatalf("page = %d: %s", response.Code, response.Body.String())
		}
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.Scope.Total != len(reporter.report.Scope.Outpoints) {
			t.Fatalf("page total = %d", page.Scope.Total)
		}
		outpoints = append(outpoints, page.Scope.Outpoints...)
		next = page.Scope.Next
		if next == "" {
			break
		}
	}
	if page.Scope.Next != "" {
		t.Fatalf("last page next = %q", page.Scope.Next)
	}
	want := append([]string(nil), reporter.report.Scope.Outpoints...)
	sort.Strings(want)
	if !reflect.DeepEqual(outpoints, want) {
		t.Fatalf("paged outpoints = %#v, want %#v", outpoints, want)
	}
	if reporter.wait != time.Millisecond {
		t.Fatalf("report wait = %s", reporter.wait)
	}
	for _, query := range []string{"?limit=0", "?limit=10001", "?limit=no", "?after=invalid"} {
		if got := tokenAdminRequest(srv, http.MethodGet, "/admin/sites/scope.example/scope"+query, "token", ""); got.Code != http.StatusBadRequest {
			t.Errorf("%s = %d", query, got.Code)
		}
	}

	off := NewServer(ServerConfig{AuthToken: "token"})
	got := tokenAdminRequest(off, http.MethodGet, "/admin/sites/scope.example/scope", "token", "")
	if got.Code != http.StatusNotFound || !strings.Contains(got.Body.String(), `"code":"gateway_off"`) {
		t.Fatalf("gateway off = %d: %s", got.Code, got.Body.String())
	}
}

func TestAdminSiteScopeCodedFailures(t *testing.T) {
	cases := []struct {
		err  error
		code int
		name string
	}{
		{gateway.ErrSiteUnknown, http.StatusNotFound, "site_unknown"},
		{gateway.ErrSiteUnresolved, http.StatusBadGateway, "site_unresolved"},
		{gateway.ErrScopeScanning, http.StatusServiceUnavailable, "scope_scanning"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{AuthToken: "token"})
			srv.SetGatewayScopeReporter(&stubSiteScopeReporter{err: tc.err})
			rec := tokenAdminRequest(srv, http.MethodGet, "/admin/sites/scope.example/scope", "token", "")
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), `"code":"`+tc.name+`"`) {
				t.Fatalf("response = %d: %s", rec.Code, rec.Body.String())
			}
			if tc.err == gateway.ErrScopeScanning && rec.Header().Get("Retry-After") != "5" {
				t.Fatalf("retry-after = %q", rec.Header().Get("Retry-After"))
			}
		})
	}

	srv := NewServer(ServerConfig{AuthToken: "token"})
	srv.SetGatewayScopeReporter(&stubSiteScopeReporter{err: errors.New("private resolver detail")})
	rec := tokenAdminRequest(srv, http.MethodGet, "/admin/sites/scope.example/scope", "token", "")
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "private resolver detail") {
		t.Fatalf("unexpected internal error response: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminSiteScopeAcceptsOperatorBRC31Key(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, operatorHex, operatorWallet := newKeyWallet(t)
	_, _, nonOperatorWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		Admin: AdminConfig{OperatorKeys: []string{operatorHex}},
	})
	srv.SetGatewayScopeReporter(&stubSiteScopeReporter{report: testSiteScopeReport()})
	t.Cleanup(srv.Close)
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	response, body := adminAuthFetch(t, operatorWallet, server.URL+"/admin/sites/scope.example/scope")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("operator BRC-31 status = %d: %s", response.StatusCode, body)
	}
	response, body = adminAuthFetch(t, nonOperatorWallet, server.URL+"/admin/sites/scope.example/scope")
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("non-operator BRC-31 status = %d: %s", response.StatusCode, body)
	}
}

func TestAdminSiteScopeConcurrentPages(t *testing.T) {
	origin := strings.Repeat("b", 64) + "_0"
	path := filepath.Join(t.TempDir(), "gateway-sites.conf")
	if err := os.WriteFile(path, []byte("origin "+origin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := gateway.NewPolicy(gateway.NewAllowlist(path, "", slog.Default()), nil)
	content := &blockedScopeContent{root: origin, started: make(chan struct{}), release: make(chan struct{})}
	close(content.release)
	reporter := gateway.NewSiteHandler(gateway.SiteHandlerConfig{Policy: policy, Content: content, ContentScope: "site"})
	srv := NewServer(ServerConfig{AuthToken: "token"})
	srv.SetGatewayScopeReporter(reporter)

	var wait sync.WaitGroup
	for range 16 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			response := tokenAdminRequest(srv, http.MethodGet, "/admin/sites/"+origin+"/scope?limit=1", "token", "")
			if response.Code != http.StatusOK {
				t.Errorf("scope page = %d: %s", response.Code, response.Body.String())
			}
		}()
	}
	wait.Wait()
}

type blockedScopeContent struct {
	root    string
	started chan struct{}
	release chan struct{}
	once    sync.Once
	calls   int
	mu      sync.Mutex
}

func (c *blockedScopeContent) Inscription(_ context.Context, txid string, vout int) ([]byte, string, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	if txid+"_"+strconv.Itoa(vout) == c.root {
		c.once.Do(func() { close(c.started) })
		<-c.release
	}
	return []byte("<html></html>"), "text/html", nil
}

func (c *blockedScopeContent) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func TestAdminSiteScopeSlowScanReturnsRetryThenCachedResult(t *testing.T) {
	origin := strings.Repeat("a", 64) + "_0"
	path := filepath.Join(t.TempDir(), "gateway-sites.conf")
	if err := os.WriteFile(path, []byte("origin "+origin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := gateway.NewPolicy(gateway.NewAllowlist(path, "", slog.Default()), nil)
	content := &blockedScopeContent{root: origin, started: make(chan struct{}), release: make(chan struct{})}
	reporter := gateway.NewSiteHandler(gateway.SiteHandlerConfig{Policy: policy, Content: content, ContentScope: "site"})
	srv := NewServer(ServerConfig{AuthToken: "token"})
	srv.SetGatewayScopeReporter(reporter)
	srv.SetGatewayScopeReportWait(5 * time.Millisecond)

	first := tokenAdminRequest(srv, http.MethodGet, "/admin/sites/"+origin+"/scope", "token", "")
	if first.Code != http.StatusServiceUnavailable || first.Header().Get("Retry-After") != "5" || !strings.Contains(first.Body.String(), `"code":"scope_scanning"`) {
		t.Fatalf("first response = %d %q: %s", first.Code, first.Header().Get("Retry-After"), first.Body.String())
	}
	select {
	case <-content.started:
	default:
		t.Fatal("scope fetch did not start")
	}
	close(content.release)

	second := tokenAdminRequest(srv, http.MethodGet, "/admin/sites/"+origin+"/scope", "token", "")
	if second.Code != http.StatusOK {
		t.Fatalf("second response = %d: %s", second.Code, second.Body.String())
	}
	// Two fetches of the root: the one shared scan, and the report's site-map
	// check of the latest version (cached per outpoint). A second scan would
	// make it three; a third request must fetch nothing more.
	if content.callCount() != 2 {
		t.Fatalf("fetch calls = %d, want one shared cached scan plus one site-map check", content.callCount())
	}
	third := tokenAdminRequest(srv, http.MethodGet, "/admin/sites/"+origin+"/scope", "token", "")
	if third.Code != http.StatusOK || content.callCount() != 2 {
		t.Fatalf("third response = %d, fetch calls = %d, want both results cached", third.Code, content.callCount())
	}
}

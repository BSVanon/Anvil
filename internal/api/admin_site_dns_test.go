package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

const siteDNSPath = "/admin/sites/dns.example/dns"

type stubSiteDNS struct {
	ip  func(context.Context, string) ([]net.IPAddr, error)
	txt func(context.Context, string) ([]string, error)
}

func (s stubSiteDNS) LookupIPAddr(ctx context.Context, name string) ([]net.IPAddr, error) {
	return s.ip(ctx, name)
}

func (s stubSiteDNS) LookupTXT(ctx context.Context, name string) ([]string, error) {
	return s.txt(ctx, name)
}

func newSiteDNSTestServer(t *testing.T, lookup SiteDNSLookup) *Server {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "root.conf")
	overlay := filepath.Join(dir, "overlay.conf")
	registration := filepath.Join(dir, "registered.conf")
	for path, sites := range map[string]string{
		root:    "domain dns.example\norigin " + strings.Repeat("a", 64) + "_0\n",
		overlay: "domain overlay.example\n", registration: "domain registered.example\n",
	} {
		if err := os.WriteFile(path, []byte(sites), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(ServerConfig{
		AuthToken:     "operator",
		GatewayAPIIPs: []string{"8.8.8.8"},
		Admin: AdminConfig{
			RootSitesFile: root, OperatorSitesFile: overlay, RegistrationSitesFile: registration, SiteDNSLookup: lookup,
		},
	})
	server.admin.siteDNS.interfaceAddrs = func() ([]net.Addr, error) {
		addrs := []net.Addr{}
		for _, address := range []string{"2001:db8::1/64", "8.8.8.8/24", "192.168.2.3/24", "127.0.0.1/8", "fe80::1/64", "fd00::1/64", "ff02::1/64"} {
			ip, prefix, err := net.ParseCIDR(address)
			if err != nil {
				panic(err)
			}
			prefix.IP = ip
			addrs = append(addrs, prefix)
		}
		return addrs, nil
	}
	return server
}

func fetchSiteDNS(t *testing.T, server *Server, path string) (siteDNSReport, []byte) {
	t.Helper()
	rec := tokenAdminRequest(server, http.MethodGet, path, "operator", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var report siteDNSReport
	raw := rec.Body.Bytes()
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	return report, raw
}

func TestAdminSiteDNSReportAndCache(t *testing.T) {
	var ipCalls, txtCalls int
	assertLookupDeadline := func(ctx context.Context) {
		t.Helper()
		until, set := ctx.Deadline()
		if !set || until.After(time.Now().Add(siteDNSLookupTimeout)) || time.Until(until) <= 0 {
			t.Fatalf("unexpected lookup deadline %v (set %t)", until, set)
		}
	}
	lookup := stubSiteDNS{
		ip: func(ctx context.Context, name string) ([]net.IPAddr, error) {
			assertLookupDeadline(ctx)
			ipCalls++
			if name != "dns.example." && name != "overlay.example." && name != "registered.example." {
				t.Fatalf("address lookup name = %q", name)
			}
			if ipCalls == 1 {
				return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("2001:db8::2")}}, nil
			}
			if ipCalls == 3 {
				return []net.IPAddr{{IP: net.ParseIP("2001:db8::1")}}, nil
			}
			return []net.IPAddr{{IP: net.ParseIP("192.168.2.3")}}, nil
		},
		txt: func(ctx context.Context, name string) ([]string, error) {
			assertLookupDeadline(ctx)
			txtCalls++
			if name != "_ordfs.dns.example." && name != "_ordfs.overlay.example." && name != "_ordfs.registered.example." {
				t.Fatalf("TXT lookup name = %q", name)
			}
			return []string{"ordfs=value", "another record"}, nil
		},
	}
	server := newSiteDNSTestServer(t, lookup)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.FixedZone("test", -6*3600))
	server.admin.siteDNS.now = func() time.Time { return now }

	first, raw := fetchSiteDNS(t, server, siteDNSPath)
	const want = `{"domain":"dns.example","a":["8.8.8.8"],"aaaa":["2001:db8::2"],"txt":["ordfs=value","another record"],"self_ips":["2001:db8::1","8.8.8.8"],"includes_self":true,"checked_at":"2026-12-18T18:00:00Z","cached":false,"error":""}`
	var gotFields, wantFields map[string]any
	if err := json.Unmarshal(raw, &gotFields); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantFields); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotFields, wantFields) {
		t.Fatalf("DNS report = %s, want %s", raw, want)
	}
	first.Cached = true
	if hit, _ := fetchSiteDNS(t, server, "/admin/sites/DNS.EXAMPLE./dns"); !reflect.DeepEqual(hit, first) {
		t.Fatalf("cache hit = %#v, want %#v", hit, first)
	}

	now = now.Add(time.Second)
	fresh, _ := fetchSiteDNS(t, server, siteDNSPath+"?fresh=1")
	if fresh.Cached || fresh.IncludesSelf || fresh.CheckedAt == first.CheckedAt || ipCalls != 2 || txtCalls != 2 {
		t.Fatalf("fresh = %#v, calls = %d/%d", fresh, ipCalls, txtCalls)
	}
	now = now.Add(9 * time.Second)
	fresh.Cached = true
	if limited, _ := fetchSiteDNS(t, server, siteDNSPath+"?fresh=1"); !reflect.DeepEqual(limited, fresh) || ipCalls != 2 || txtCalls != 2 {
		t.Fatalf("rate-limited = %#v, calls = %d/%d", limited, ipCalls, txtCalls)
	}
	now = now.Add(time.Second)
	if next, _ := fetchSiteDNS(t, server, siteDNSPath+"?fresh=1"); next.Cached || !next.IncludesSelf || ipCalls != 3 || txtCalls != 3 {
		t.Fatalf("next fresh = %#v, calls = %d/%d", next, ipCalls, txtCalls)
	}
	for _, name := range []string{"overlay.example", "registered.example"} {
		if other, _ := fetchSiteDNS(t, server, "/admin/sites/"+name+"/dns?fresh=1"); other.Cached || other.Domain != name {
			t.Fatalf("independent domain = %#v", other)
		}
	}
	now = now.Add(59 * time.Second)
	if beforeExpiry, _ := fetchSiteDNS(t, server, siteDNSPath); !beforeExpiry.Cached || ipCalls != 5 || txtCalls != 5 {
		t.Fatalf("before expiry = %#v, calls = %d/%d", beforeExpiry, ipCalls, txtCalls)
	}
	now = now.Add(time.Second)
	if expired, _ := fetchSiteDNS(t, server, siteDNSPath); expired.Cached || ipCalls != 6 || txtCalls != 6 {
		t.Fatalf("expired = %#v, calls = %d/%d", expired, ipCalls, txtCalls)
	}
}

func TestAdminSiteDNSEntryErrorsAndOperatorGate(t *testing.T) {
	server := newSiteDNSTestServer(t, stubSiteDNS{})
	for _, tc := range []struct {
		entry, code string
		status      int
	}{
		{"unknown.example", "site_unknown", http.StatusNotFound},
		{"bad%20domain.example", "site_invalid", http.StatusBadRequest},
		{strings.Repeat("a", 64) + "_0", "site_not_domain", http.StatusBadRequest},
		{"8.8.8.8", "site_not_domain", http.StatusBadRequest},
		{"2001:db8::1", "site_not_domain", http.StatusBadRequest},
	} {
		rec := tokenAdminRequest(server, http.MethodGet, "/admin/sites/"+tc.entry+"/dns", "operator", "")
		var body codedError
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if rec.Code != tc.status || body.Code != tc.code {
			t.Fatalf("%q got %d %s, want %d %s", tc.entry, rec.Code, body.Code, tc.status, tc.code)
		}
	}
	refused := tokenAdminRequest(server, http.MethodGet, siteDNSPath+"?fresh=1", "non-operator", "")
	if refused.Code != http.StatusUnauthorized || !strings.Contains(refused.Body.String(), "authentication required") {
		t.Fatalf("non-operator = %d %s", refused.Code, refused.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, siteDNSPath+"?fresh=1", nil)
	pattern, spec := server.scopedRoute(req)
	if pattern != "GET /admin/sites/{entry}/dns" || spec.scope != "admin_read" {
		t.Fatalf("fresh route scope = %q %q", pattern, spec.scope)
	}
}

func TestAdminSiteDNSRefusesUnlistedIdentity(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, operatorHex, _ := newKeyWallet(t)
	_, _, nonOperatorWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		Admin: AdminConfig{OperatorKeys: []string{operatorHex}, SiteDNSLookup: stubSiteDNS{}},
	})
	t.Cleanup(srv.Close)
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	response, body := adminAuthFetch(t, nonOperatorWallet, server.URL+siteDNSPath+"?fresh=1")
	if response.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "forbidden") {
		t.Fatalf("unlisted identity = %d %s", response.StatusCode, body)
	}
}

func TestSiteDNSCacheCapacityPreservesFreshLimit(t *testing.T) {
	dns := newSiteDNSCache(stubSiteDNS{
		ip:  func(context.Context, string) ([]net.IPAddr, error) { return nil, nil },
		txt: func(context.Context, string) ([]string, error) { return nil, nil },
	})
	dns.interfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	dns.now = func() time.Time { return now }
	ctx := context.Background()
	dns.report(ctx, "fresh.example", nil, true)
	now = now.Add(time.Second)
	for i := range siteDNSCacheCapacity {
		dns.report(ctx, fmt.Sprintf("site-%d.example", i), nil, false)
	}
	if len(dns.entries) != siteDNSCacheCapacity {
		t.Fatalf("cache size = %d", len(dns.entries))
	}
	if report := dns.report(ctx, "fresh.example", nil, true); !report.Cached {
		t.Fatal("eviction bypassed the fresh rate limit")
	}
}

func TestAdminSiteDNSSanitizesResolverErrors(t *testing.T) {
	const private = "private-resolver.example"
	for _, tc := range []struct {
		err  error
		word string
	}{
		{&net.DNSError{Err: "timed out", Server: private, IsTimeout: true}, "timeout"},
		{context.DeadlineExceeded, "timeout"},
		{&net.DNSError{Err: "no such host", Server: private, IsNotFound: true}, "nxdomain"},
		{&net.DNSError{Err: "connection refused", Server: private}, "refused"},
		{&net.DNSError{Err: "server misbehaving", Server: private, IsTemporary: true}, "servfail"},
		{errors.New(private), "other"},
	} {
		t.Run(tc.word+"/"+tc.err.Error(), func(t *testing.T) {
			lookup := stubSiteDNS{
				ip: func(context.Context, string) ([]net.IPAddr, error) {
					return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
				},
				txt: func(context.Context, string) ([]string, error) { return nil, tc.err },
			}
			result, raw := fetchSiteDNS(t, newSiteDNSTestServer(t, lookup), siteDNSPath)
			if result.Error != tc.word || !result.IncludesSelf || result.TXT == nil || strings.Contains(string(raw), private) || strings.Contains(string(raw), tc.err.Error()) {
				t.Fatalf("unexpected response: %s", raw)
			}
		})
	}
}

func TestAdminSiteDNSProxyAll(t *testing.T) {
	netguard.ResetForTest(t)
	if err := netguard.Configure("socks5h://127.0.0.1:1", "all"); err != nil {
		t.Fatal(err)
	}
	server := newSiteDNSTestServer(t, nil)
	got, raw := fetchSiteDNS(t, server, siteDNSPath)
	if got.Error != "proxy_all" || got.IncludesSelf || got.Cached {
		t.Fatalf("proxy-all response = %s", raw)
	}
	for _, list := range [][]string{got.A, got.AAAA, got.TXT, got.SelfIPs} {
		if list == nil || len(list) != 0 {
			t.Fatalf("proxy-all response contains nonempty or null list: %s", raw)
		}
	}
	if strings.Contains(string(raw), netguard.ErrLocalDNSOff.Error()) {
		t.Fatalf("proxy-all response leaked resolver error: %s", raw)
	}
}

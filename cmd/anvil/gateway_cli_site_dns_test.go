package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
)

type cliSiteDNSLookup struct{}

func (cliSiteDNSLookup) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
}

func (cliSiteDNSLookup) LookupTXT(context.Context, string) ([]string, error) {
	return []string{"ordfs=example"}, nil
}

func TestGatewaySiteDNSCLIMatchesRoute(t *testing.T) {
	sitesPath := filepath.Join(t.TempDir(), "sites.conf")
	if err := os.WriteFile(sitesPath, []byte("domain dns.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const path = "/admin/sites/dns.example/dns"
	var srv *api.Server
	var freshRequests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == path && r.URL.Query().Get("fresh") == "1" {
			freshRequests.Add(1)
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	configPath, token, _ := walletTestConfig(t, "http://"+server.Listener.Addr().String())
	srv = api.NewServer(api.ServerConfig{
		AuthToken: token, GatewayAPIIPs: []string{"8.8.8.8"},
		Admin: api.AdminConfig{RootSitesFile: sitesPath, SiteDNSLookup: cliSiteDNSLookup{}},
	})
	server.Start()

	first := captureStdout(t, func() {
		cmdGatewaySite([]string{"dns", "dns.example", "--json", "--fresh", "--config", configPath})
	})
	if !strings.Contains(first, `"cached":false`) || freshRequests.Load() != 1 {
		t.Fatalf("first --fresh output = %q, fresh requests = %d", first, freshRequests.Load())
	}
	request, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	want, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || !bytes.Contains(want, []byte(`"cached":true`)) {
		t.Fatalf("route = %d %s", response.StatusCode, want)
	}
	got := captureStdout(t, func() {
		cmdGatewaySite([]string{"dns", "DNS.EXAMPLE.", "--json", "--config", configPath})
	})
	if got != string(want) {
		t.Fatalf("CLI JSON = %q, want %q", got, want)
	}
	var human bytes.Buffer
	if err := runGatewaySiteDNS(&human, []string{"dns.example", "--config", configPath}); err != nil {
		t.Fatal(err)
	}
	for _, phrase := range []string{"dns.example DNS", "A: [8.8.8.8]", "TXT: [\"ordfs=example\"]", "Includes this node: true"} {
		if !strings.Contains(human.String(), phrase) {
			t.Fatalf("human output %q missing %q", human.String(), phrase)
		}
	}
	if err := runGatewaySiteDNS(&human, []string{"8.8.8.8", "--config", configPath}); err == nil || !strings.Contains(err.Error(), "site_not_domain") {
		t.Fatalf("CLI route error = %v", err)
	}
}

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const (
	testGatewayIPv4 = "89.144.47.58"
	testGatewayIPv6 = "2a0f:85c1:b73:5dd::a"
	testStableIPv6  = "2a0f85c10b7305dd000000000000000a 02 40 00 80 eth0\n"
)

func testIPAddresses(t *testing.T, cidrs ...string) []net.Addr {
	t.Helper()
	out := make([]net.Addr, 0, len(cidrs))
	for _, cidr := range cidrs {
		ip, subnet, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		subnet.IP = ip
		out = append(out, subnet)
	}
	return out
}

func TestDeployAPIIPsAuto(t *testing.T) {
	testNATOnly := "no public address on this machine's interfaces (NAT?) — set ANVIL_API_IPS to the server's public IP(s)"
	for _, tt := range []struct {
		name    string
		ipv4    []string
		proc    string
		want    []string
		wantErr string
	}{
		{
			name: "public v4 and stable v6",
			ipv4: []string{testGatewayIPv4 + "/24", testGatewayIPv4 + "/32", "100.64.0.1/10", "10.0.0.1/24", "2a0f:85c1:b73:5dd::1/64", "::ffff:8.8.8.8/120"},
			proc: testStableIPv6 +
				"2a0f85c10b7305dd000000000000000b 02 40 00 81 eth0\n" +
				"2a0f85c10b7305dd000000000000000c 02 40 00 a0 eth0\n" +
				"2a0f85c10b7305dd000000000000000d 02 40 00 c0 eth0\n" +
				"2a0f85c10b7305dd000000000000000e 02 40 00 88 eth0\n" +
				"fd00000000000000000000000000000f 02 40 00 80 eth0\n",
			want: []string{testGatewayIPv4, testGatewayIPv6},
		},
		{name: "NAT", ipv4: []string{"192.168.0.1/24", "127.0.0.1/8"}, wantErr: testNATOnly},
		{name: "too many", ipv4: []string{"1.1.1.1/24", "1.1.1.2/24", "1.1.1.3/24", "1.1.1.4/24"}, proc: testStableIPv6, wantErr: "found more than 4 public addresses — set ANVIL_API_IPS to an explicit list"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveDeployAPIIPs("auto", func() ([]net.Addr, []byte, error) {
				return testIPAddresses(t, tt.ipv4...), []byte(tt.proc), nil
			})
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("auto error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || !slices.Equal(got, tt.want) {
				t.Fatalf("auto = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

func TestUnattendedGatewayAPIIPsFlag(t *testing.T) {
	t.Setenv("ANVIL_API_IPS", "auto")
	options := parseDeployOptions([]string{"--api-ips", "89.144.47.58, 2A0F:85C1:B73:5DD::A", "--config-dir", t.TempDir()})
	env := mapEnv(map[string]string{"ANVIL_MODE": "gateway", "ANVIL_UNATTENDED": "1"})
	deps := guidedDeps{out: io.Discard, env: env}
	if _, err := collectGuidedAnswers(&deps); err == nil || !strings.Contains(err.Error(), "ANVIL_API_HOST or ANVIL_API_IPS") {
		t.Fatalf("unattended error = %v", err)
	}
	if !options.apiIPsSet {
		t.Fatal("--api-ips was not set")
	}
	deps.apiIPsFlag = &options.apiIPs
	answers, err := collectGuidedAnswers(&deps)
	if err != nil {
		t.Fatal(err)
	}
	options, err = applyGuidedAnswers(options, answers, false)
	if err != nil {
		t.Fatal(err)
	}
	options.apiIPReader = func() ([]net.Addr, []byte, error) {
		t.Fatal("explicit --api-ips must bypass auto discovery")
		return nil, nil, nil
	}
	_, plans := resolveDeployOptions(options)
	if got := plans[0].configContent; !strings.Contains(got, `api_ips = ["89.144.47.58", "2a0f:85c1:b73:5dd::a"]`) || strings.Contains(got, "api_host =") {
		t.Fatalf("IP-only config did not render as expected:\n%s", got)
	}
}

func TestFoundryIPGatewayInstallRenderAndWiring(t *testing.T) {
	dir := t.TempDir()
	peer4 := goldenPeerA.PubKey + "@ws://89.144.47.58:8333@https://89.144.47.58"
	peer6 := goldenPeerA.PubKey + "@ws://[2a0f:85c1:b73:5dd::a]:8333@https://[2a0f:85c1:b73:5dd::a]"
	deps := guidedDeps{out: io.Discard, env: mapEnv(map[string]string{
		"ANVIL_MODE": "gateway", "ANVIL_UNATTENDED": "1", "ANVIL_API_IPS": "auto", "ANVIL_GATEWAY_PEERS": peer4 + "," + peer6,
	})}
	answers, err := collectGuidedAnswers(&deps)
	if err != nil {
		t.Fatal(err)
	}
	options := parseDeployOptions([]string{"--config-dir", dir, "--data-dir", dir, "--install-dir", dir,
		"--set", `gateway.https_listen="127.0.0.1:0"`, "--set", `gateway.http_listen="127.0.0.1:0"`})
	options, err = applyGuidedAnswers(options, answers, false)
	if err != nil {
		t.Fatal(err)
	}
	options.apiIPReader = func() ([]net.Addr, []byte, error) {
		return testIPAddresses(t, testGatewayIPv4+"/24"), []byte(testStableIPv6), nil
	}
	_, plans := resolveDeployOptions(options)
	cfg := loadIPGatewayTestConfig(t, dir, plans[0].configContent)
	if cfg.Gateway.APIHost != "" || cfg.Node.PublicURL != "" || !slices.Equal(cfg.Gateway.APIIPs, []string{testGatewayIPv4, testGatewayIPv6}) {
		t.Fatalf("gateway identity = %q, %v, public URL = %q", cfg.Gateway.APIHost, cfg.Gateway.APIIPs, cfg.Node.PublicURL)
	}
	mesh := []string{"ws://89.144.47.58:8333", "ws://[2a0f:85c1:b73:5dd::a]:8333"}
	overlays := []string{"https://89.144.47.58", "https://[2a0f:85c1:b73:5dd::a]"}
	if !slices.Equal(cfg.Mesh.Seeds, mesh) || !slices.Equal(cfg.Overlay.NamedPeers, overlays) || !slices.Equal(cfg.BSV.HeaderFallbackPeers, overlays) {
		t.Fatalf("loaded peers: mesh=%v overlay=%v header fallback=%v", cfg.Mesh.Seeds, cfg.Overlay.NamedPeers, cfg.BSV.HeaderFallbackPeers)
	}
	registry := renderGatewayPeersBlock([]gatewayPeer{
		{PubKey: goldenPeerA.PubKey, MeshURL: mesh[0], OverlayURL: overlays[0]},
		{PubKey: goldenPeerA.PubKey, MeshURL: mesh[1], OverlayURL: overlays[1]},
	})
	if !strings.Contains(plans[0].configContent, registry) || !strings.Contains(registry, peer4) || !strings.Contains(registry, peer6) {
		t.Fatalf("rendered peer registry does not preserve both peer forms")
	}
	var listeners []*http.Server
	router := gatewayHandlerRegistered(context.Background(), cfg, newTestAPIServer(t), slog.Default(), nil, nil, nil, func(server *http.Server) {
		listeners = append(listeners, server)
		t.Cleanup(func() { _ = server.Close() })
	})
	if len(listeners) != 2 {
		t.Fatalf("got %d gateway listeners, want 2", len(listeners))
	}
	for _, overlay := range overlays {
		t.Run(overlay, func(t *testing.T) {
			for _, handler := range []http.Handler{router, listeners[0].Handler} {
				r := httptest.NewRequest(http.MethodGet, overlay+"/stats", nil)
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"gateway"`) {
					t.Fatalf("API response is %d %s", w.Code, w.Body.String())
				}
			}
			r := httptest.NewRequest(http.MethodGet, strings.Replace(overlay, "https:", "http:", 1)+":80/stats", nil)
			w := httptest.NewRecorder()
			listeners[1].Handler.ServeHTTP(w, r)
			if w.Code != http.StatusPermanentRedirect || w.Header().Get("Location") != overlay+"/stats" {
				t.Fatalf("port 80 response is %d, Location=%q", w.Code, w.Header().Get("Location"))
			}
		})
	}
}

func loadIPGatewayTestConfig(t *testing.T, dir, raw string) *config.Config {
	t.Helper()
	path := filepath.Join(dir, "node-a.toml")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestGatewayInfoPrintsIPPeerForms(t *testing.T) {
	dir := t.TempDir()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	raw := "[gateway]\nenabled = true\napi_ips = [\"89.144.47.58\", \"2a0f:85c1:b73:5dd::a\"]\n"
	loadIPGatewayTestConfig(t, dir, raw+fmt.Sprintf("[identity]\nwif = %q\n", key.Wif()))
	out := captureStdout(t, func() { cmdGatewayInfo([]string{"-config", filepath.Join(dir, "node-a.toml")}) })
	pub := fmt.Sprintf("%x", key.PubKey().Compressed())
	want := "Identity:     " + pub + "\n" +
		"API IPs:      89.144.47.58, 2a0f:85c1:b73:5dd::a\n" +
		pub + "@ws://89.144.47.58:8333@https://89.144.47.58\n" +
		pub + "@ws://[2a0f:85c1:b73:5dd::a]:8333@https://[2a0f:85c1:b73:5dd::a]\n"
	if out != want {
		t.Fatalf("gateway info = %q, want %q", out, want)
	}
}

func TestAdminDoctorReportsGatewayAPIIPs(t *testing.T) {
	dir := t.TempDir()
	cfg := loadIPGatewayTestConfig(t, dir, fmt.Sprintf("[gateway]\nenabled = true\napi_ips = [%q, %q]\n", testGatewayIPv4, testGatewayIPv6))
	inputs := baseDoctorInputs(cfg)
	setParityOuterEdges(&inputs, time.Now())
	const token = "operator-token"
	srv := api.NewServer(api.ServerConfig{AuthToken: token, DataDir: dir, Admin: api.AdminConfig{Doctor: inputs}})
	req := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
	req.Header.Set("X-Anvil-Auth", token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/doctor = %d: %s", rec.Code, rec.Body.String())
	}
	var report doctor.Report
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	var ips []string
	for _, result := range report.Results {
		if result.ID != "gateway.api_ips" {
			continue
		}
		ip, ok := result.Fields["ip"].(string)
		if !ok || (result.Status != doctor.StatusOK && result.Status != doctor.StatusWarn) {
			t.Fatalf("unexpected gateway API IP result: %#v", result)
		}
		ips = append(ips, ip)
	}
	slices.Sort(ips)
	if !slices.Equal(ips, []string{testGatewayIPv6, testGatewayIPv4}) {
		t.Fatalf("gateway API IPs = %v, want %s and %s", ips, testGatewayIPv4, testGatewayIPv6)
	}
}

func TestDoctorGatewayIPs(t *testing.T) {
	var issues int
	out := captureStdout(t, func() {
		issues = doctorGatewayIPs([]string{testGatewayIPv4, testGatewayIPv6, "192.168.0.1"}, func() ([]net.Addr, error) {
			return testIPAddresses(t, testGatewayIPv4+"/24"), nil
		})
	})
	want := "  ✓ gateway.api_ips 89.144.47.58 is on a local interface\n" +
		"  ⚠ gateway.api_ips 2a0f:85c1:b73:5dd::a is not on any local interface (expected with 1:1 NAT)\n" +
		"  ✗ gateway.api_ips 192.168.0.1 is not a public IP\n"
	if out != want || issues != 1 {
		t.Fatalf("doctor = %q, issues=%d, want %q, issues=1", out, issues, want)
	}
}

func TestNamedGatewayConfigAndRoutingRegression(t *testing.T) {
	dir := t.TempDir()
	raw := `[node]
mode = "gateway"
public_url = "https://API.example"

[gateway]
enabled = true
api_host = "api.example"
`
	cfg := loadIPGatewayTestConfig(t, dir, raw)
	defaults, err := config.Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	want := defaults.Gateway
	want.Enabled, want.APIHost, want.SitesFile = true, "api.example", filepath.Join(dir, "gateway-sites.conf")
	if !reflect.DeepEqual(cfg.Gateway, want) || cfg.Node.PublicURL != "https://API.example" {
		t.Fatalf("resolved gateway = %+v, want %+v, public URL = %q", cfg.Gateway, want, cfg.Node.PublicURL)
	}
	rt := &gateway.Router{
		APIHost: cfg.Gateway.APIHost,
		APIIPs:  gateway.NewAPIIPSet(cfg.Gateway.APIIPs),
		API:     http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		Mesh:    http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusSwitchingProtocols) }),
	}
	for _, tt := range []struct {
		host, path, sni string
		want            int
	}{
		{"API.example.:443", "/status", "", 204},
		{"127.0.0.1:9333", "/status", "", 204},
		{"site.example", "/status", "", 404},
		{"89.144.47.58", "/status", "", 404},
		{"api.example", "/mesh", "API.example", 101},
		{"api.example", "/mesh", "site.example", 204},
		{"site.example", "/mesh", "api.example", 404},
	} {
		r := httptest.NewRequest(http.MethodGet, tt.path, nil)
		r.Host, r.TLS = tt.host, &tls.ConnectionState{ServerName: tt.sni}
		w := httptest.NewRecorder()
		rt.ServeHTTP(w, r)
		if w.Code != tt.want {
			t.Errorf("%s%s with SNI %q got %d, want %d", tt.host, tt.path, tt.sni, w.Code, tt.want)
		}
	}
}

func TestGatewayAPIIPsOperatorDocs(t *testing.T) {
	for path, required := range map[string][]string{
		"../../docs/operator/settings.md": {"| `gateway.api_ips` |", "four distinct public"},
		"../../docs/operator/install.md":  {"`ANVIL_API_IPS`", "`--api-ips`", "`auto`"},
		"../../anvil.example.toml":        {"# api_ips = []"},
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, token := range required {
			if !strings.Contains(string(data), token) {
				t.Errorf("%s is missing %q", path, token)
			}
		}
	}
}

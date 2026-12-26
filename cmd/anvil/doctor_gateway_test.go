package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// captureStdout runs fn with os.Stdout redirected to a pipe and returns
// everything it printed, so doctorGatewayChecks's pass/fail/warn output
// (which prints directly, like the rest of cmdDoctor) can be asserted on
// without a dependency-injected writer.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()

	fn()

	_ = w.Close()
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	return buf.String()
}

// noTXTStatus and foundTXTStatus are stub txtStatus functions —
// doctorGatewayChecks must never make a real DNS lookup in a test.
func noTXTStatus(ctx context.Context, domain string) string { return "no _ordfs TXT record found" }
func foundTXTStatus(ctx context.Context, domain string) string {
	return "ordfs=" + domain + "_origin_0"
}

func TestDoctorGatewaySkipsSiteTXTLookupsInAllMode(t *testing.T) {
	netguard.ResetForTest(t)
	if err := netguard.Configure("socks5h://127.0.0.1:1", "all"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sites := dir + "/sites.conf"
	if err := os.WriteFile(sites, []byte("domain site.example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Gateway: config.GatewayConfig{Enabled: true, SitesFile: sites}}
	called := false
	out := captureStdout(t, func() {
		doctorGatewayChecks(cfg, noAPIURL, func(context.Context, string) string {
			called = true
			return "unexpected"
		}, noPortBound)
	})
	if called || !strings.Contains(out, "gateway site TXT lookups are off") || !strings.Contains(out, "local DNS is off in `all` mode") {
		t.Fatalf("called=%v output=%q, want an all-mode skipped row", called, out)
	}
}

// noAPIURL and noPortBound are this test file's default apiURL/portBound
// stubs: a port on loopback nothing listens on (httpGet fails fast,
// returning nil rather than hanging) and a bind check that always
// reports unbound. Every test below that doesn't care about the TLS
// bind/replication checks specifically uses these, so that behaviour
// stays opt-in per test rather than the default.
const noAPIURL = "http://127.0.0.1:1"

func noPortBound(addr string) bool { return false }

func TestDoctorGatewayChecks_DisabledShortCircuits(t *testing.T) {
	cfg := &config.Config{}
	var called bool
	issues := doctorGatewayChecks(cfg, noAPIURL, func(ctx context.Context, domain string) string {
		called = true
		return "ordfs=x"
	}, noPortBound)
	if issues != 0 {
		t.Errorf("issues = %d, want 0 for a disabled gateway", issues)
	}
	if called {
		t.Error("doctorGatewayChecks called txtStatus although the gateway is disabled")
	}
}

func TestDoctorGatewayChecks_ModeAlwaysReported(t *testing.T) {
	cfg := &config.Config{}
	cfg.Node.Mode = "gateway"
	out := captureStdout(t, func() { doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
	if !bytes.Contains([]byte(out), []byte("mode: gateway")) {
		t.Errorf("expected output to report the mode, got:\n%s", out)
	}

	cfg2 := &config.Config{}
	out2 := captureStdout(t, func() { doctorGatewayChecks(cfg2, noAPIURL, noTXTStatus, noPortBound) })
	if !bytes.Contains([]byte(out2), []byte("mode: standard")) {
		t.Errorf("expected an empty mode to report as standard, got:\n%s", out2)
	}
}

func TestDoctorGatewayChecks_SitesFileParseErrorIsAnIssue(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.Gateway.Enabled = true
	// A directory where a file is expected makes os.ReadFile fail with a
	// real I/O error (not os.IsNotExist), which readSiteEntries propagates.
	cfg.Gateway.SitesFile = dir

	issues := doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound)
	if issues < 1 {
		t.Errorf("issues = %d, want at least 1 when the sites file fails to parse", issues)
	}
}

func TestDoctorGatewayChecks_NoSitesConfiguredIsNotAnIssue(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.Enabled = true
	cfg.Gateway.SitesFile = t.TempDir() + "/gateway-sites.conf" // does not exist
	cfg.Overlay.NamedPeers = []string{"https://peer.example"}
	cfg.Mesh.AllowedPeers = []string{"02" + strings.Repeat("a", 64)}

	issues := doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound)
	if issues != 0 {
		t.Errorf("issues = %d, want 0 for an enabled gateway with no sites yet and a closed posture", issues)
	}
}

func TestDoctorGatewayChecks_TXTStatusIsWarnNotIssue(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.Gateway.Enabled = true
	cfg.Gateway.SitesFile = dir + "/gateway-sites.conf"
	cfg.Overlay.NamedPeers = []string{"https://peer.example"}
	cfg.Mesh.AllowedPeers = []string{"02" + strings.Repeat("a", 64)}
	if err := os.WriteFile(cfg.Gateway.SitesFile, []byte("domain example.com\n"), 0640); err != nil {
		t.Fatal(err)
	}

	t.Run("missing TXT record", func(t *testing.T) {
		var issues int
		out := captureStdout(t, func() { issues = doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if issues != 0 {
			t.Errorf("issues = %d, want 0 — a missing TXT record is a warning, not an issue", issues)
		}
		if !bytes.Contains([]byte(out), []byte("example.com")) {
			t.Errorf("expected output to mention example.com, got:\n%s", out)
		}
	})

	t.Run("found TXT record", func(t *testing.T) {
		var issues int
		out := captureStdout(t, func() { issues = doctorGatewayChecks(cfg, noAPIURL, foundTXTStatus, noPortBound) })
		if issues != 0 {
			t.Errorf("issues = %d, want 0", issues)
		}
		if !bytes.Contains([]byte(out), []byte("ordfs=")) {
			t.Errorf("expected output to show the resolved origin, got:\n%s", out)
		}
	})
}

func TestDoctorGatewayChecks_ContentScopeAnyOverridesServeWarnsButIsNotAnIssue(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.Gateway.Enabled = true
	cfg.Gateway.ContentScope = "any"
	cfg.Content.Serve = config.ContentServeOff
	cfg.Gateway.SitesFile = dir + "/gateway-sites.conf"
	cfg.Overlay.NamedPeers = []string{"https://peer.example"}
	cfg.Mesh.AllowedPeers = []string{"02" + strings.Repeat("a", 64)}
	if err := os.WriteFile(cfg.Gateway.SitesFile, []byte("domain example.com\n"), 0640); err != nil {
		t.Fatal(err)
	}

	var issues int
	out := captureStdout(t, func() { issues = doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
	if issues != 0 {
		t.Errorf(`issues = %d, want 0 — content_scope="any" overriding serve is a warning, not an issue`, issues)
	}
	for _, want := range []string{"example.com", `serve="off"`, `content_scope="any"`} {
		if !bytes.Contains([]byte(out), []byte(want)) {
			t.Errorf("expected output to contain %q, got:\n%s", want, out)
		}
	}
}

func TestDoctorGatewayChecks_ContentScopeSiteDoesNotWarnEvenWhenServeIsNarrowed(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.Gateway.Enabled = true
	cfg.Gateway.ContentScope = "site"
	cfg.Content.Serve = config.ContentServeOff
	cfg.Gateway.SitesFile = dir + "/gateway-sites.conf"
	if err := os.WriteFile(cfg.Gateway.SitesFile, []byte("domain example.com\n"), 0640); err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() { doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
	if bytes.Contains([]byte(out), []byte("content_scope")) {
		t.Errorf(`did not expect a content_scope warning when content_scope is "site", got:\n%s`, out)
	}
}

func TestDoctorGatewayChecks_ClosedPostureWarnings(t *testing.T) {
	base := func() *config.Config {
		cfg := &config.Config{}
		cfg.Gateway.Enabled = true
		cfg.Gateway.SitesFile = t.TempDir() + "/gateway-sites.conf"
		cfg.Overlay.NamedPeers = []string{"https://peer.example"}
		cfg.Mesh.AllowedPeers = []string{"02" + strings.Repeat("a", 64)}
		cfg.Gateway.AcceptTOS = true // part of a genuinely warning-free posture now too
		return cfg
	}

	t.Run("fully closed posture: no warnings, no issues", func(t *testing.T) {
		cfg := base()
		var issues int
		out := captureStdout(t, func() { issues = doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if issues != 0 {
			t.Errorf("issues = %d, want 0", issues)
		}
		if bytes.Contains([]byte(out), []byte("⚠")) {
			t.Errorf("expected no warnings for a fully closed posture, got:\n%s", out)
		}
	})

	t.Run("public_url set that nothing publishes passes and is not an issue", func(t *testing.T) {
		cfg := base()
		cfg.Node.PublicURL = "https://gateway.example.org:9333"
		var issues int
		out := captureStdout(t, func() { issues = doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if issues != 0 {
			t.Errorf("issues = %d, want 0", issues)
		}
		if !bytes.Contains([]byte(out), []byte("✓ [node] public_url is set and nothing publishes it")) || bytes.Contains([]byte(out), []byte("⚠")) {
			t.Errorf("expected a passing public_url row and no warning, got:\n%s", out)
		}
	})

	t.Run("empty named_peers warns but is not an issue", func(t *testing.T) {
		cfg := base()
		cfg.Overlay.NamedPeers = nil
		var issues int
		out := captureStdout(t, func() { issues = doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if issues != 0 {
			t.Errorf("issues = %d, want 0", issues)
		}
		if !bytes.Contains([]byte(out), []byte("named_peers")) {
			t.Errorf("expected a named_peers warning, got:\n%s", out)
		}
	})

	t.Run("empty allowed_peers warns but is not an issue", func(t *testing.T) {
		cfg := base()
		cfg.Mesh.AllowedPeers = nil
		var issues int
		out := captureStdout(t, func() { issues = doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if issues != 0 {
			t.Errorf("issues = %d, want 0", issues)
		}
		if !bytes.Contains([]byte(out), []byte("allowed_peers")) {
			t.Errorf("expected an allowed_peers warning, got:\n%s", out)
		}
	})

	t.Run("closed with no members passes", func(t *testing.T) {
		cfg := base()
		cfg.Mesh.Closed = true
		cfg.Mesh.AllowedPeers = nil
		out := captureStdout(t, func() { doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if !bytes.Contains([]byte(out), []byte("✓ closed mesh, no member peers yet")) ||
			bytes.Contains([]byte(out), []byte("[mesh] allowed_peers is empty")) {
			t.Fatalf("expected closed mesh pass without allowed_peers warning, got:\n%s", out)
		}
	})

	t.Run("default public header fallback peer warns but is not an issue", func(t *testing.T) {
		defaultPeer := config.DefaultHeaderFallbackPeers()[0]
		cfg := base()
		cfg.BSV.HeaderFallbackPeers = []string{defaultPeer}
		var issues int
		out := captureStdout(t, func() { issues = doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if issues != 0 {
			t.Errorf("issues = %d, want 0", issues)
		}
		if !bytes.Contains([]byte(out), []byte(defaultPeer)) {
			t.Errorf("expected a warning naming %s, got:\n%s", defaultPeer, out)
		}
	})

	t.Run("a non-default header fallback peer does not warn", func(t *testing.T) {
		defaultPeer := config.DefaultHeaderFallbackPeers()[0]
		cfg := base()
		cfg.BSV.HeaderFallbackPeers = []string{"https://peer.example"}
		out := captureStdout(t, func() { doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if bytes.Contains([]byte(out), []byte(defaultPeer)) {
			t.Errorf("did not expect the default-peer warning when it is not configured, got:\n%s", out)
		}
	})
}

func TestDoctorGatewayMeshChecks(t *testing.T) {
	t.Run("no HTTPS listener: the TLS route is not offered and nothing warns", func(t *testing.T) {
		for _, wif := range []string{"", paymentTestWIF} {
			cfg := &config.Config{}
			cfg.Gateway.Enabled = true
			cfg.Gateway.APIHost = "api.example.org"
			cfg.Identity.WIF = wif
			out := captureStdout(t, func() { doctorGatewayMeshChecks(cfg) })
			if strings.Contains(out, "⚠") || strings.Contains(out, "gateway /mesh is served") {
				t.Fatalf("identity set=%v: doctor warned or claimed a route that was never offered:\n%s", wif != "", out)
			}
			if !strings.Contains(out, "gateway TLS mesh not offered") {
				t.Fatalf("identity set=%v: doctor did not say the TLS route is not offered:\n%s", wif != "", out)
			}
		}
	})

	t.Run("does not report the TLS route without a usable identity", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Gateway.Enabled = true
		cfg.Gateway.APIHost = "api.example.org"
		cfg.Gateway.HTTPSListen = ":443"
		out := captureStdout(t, func() { doctorGatewayMeshChecks(cfg) })
		if strings.Contains(out, "gateway /mesh is served") {
			t.Fatalf("doctor reported an unserved TLS mesh route as served:\n%s", out)
		}
		if !strings.Contains(out, "identity") {
			t.Fatalf("doctor did not explain that the identity is unavailable:\n%s", out)
		}
	})

	t.Run("reports 443 route and plaintext peer replacement", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Gateway.APIHost = "api.example.org"
		cfg.Gateway.HTTPSListen = ":443"
		cfg.Identity.WIF = paymentTestWIF
		cfg.Node.Listen = "0.0.0.0:8333"
		cfg.Mesh.Seeds = []string{"ws://peer.example.org:8333", "wss://current.example.org/mesh"}
		out := captureStdout(t, func() { doctorGatewayMeshChecks(cfg) })
		for _, want := range []string{
			"gateway /mesh is served on 443: wss://api.example.org/mesh",
			"switch to wss://peer.example.org/mesh",
			"plaintext mesh fallback enabled on 0.0.0.0:8333",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("doctor output missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "current.example.org") {
			t.Errorf("doctor should not advise replacing an existing wss peer:\n%s", out)
		}
	})

	t.Run("disabled plaintext listener does not advise opening 8333", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Gateway.APIHost = "api.example.org"
		cfg.Gateway.HTTPSListen = ":443"
		cfg.Identity.WIF = paymentTestWIF
		out := captureStdout(t, func() { doctorGatewayMeshChecks(cfg) })
		if !strings.Contains(out, "plaintext mesh listener disabled") || strings.Contains(out, "8333") {
			t.Fatalf("doctor should confirm the disabled listener without port-opening advice:\n%s", out)
		}
	})
}

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/config"
)

// writeGatewayTestConfig renders a valid gateway config (the same
// template deploy writes, proven byte-exact by
// TestRenderGatewayConfigGolden_TwoPeers) to dir/node-a.toml, optionally
// with an identity WIF appended, and returns its path.
func writeGatewayTestConfig(t *testing.T, dir, apiHost, wif string) string {
	t.Helper()
	content := renderGatewayConfig("a", filepath.Join(dir, "data"), dir, apiHost, "test-gateway", gatewayDeployArgs{Peers: []gatewayPeer{goldenPeerA}})
	if wif != "" {
		content += fmt.Sprintf("\n[identity]\nwif = %q\n", wif)
	}
	path := filepath.Join(dir, "node-a.toml")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadGatewayConfigOrFatal_Success(t *testing.T) {
	dir := t.TempDir()
	path := writeGatewayTestConfig(t, dir, "gateway-a.example.org", "")

	cfg := loadGatewayConfigOrFatal(path)
	if !cfg.Gateway.Enabled {
		t.Error("loaded config has Gateway.Enabled = false, want true")
	}
	if cfg.Gateway.APIHost != "gateway-a.example.org" {
		t.Errorf("Gateway.APIHost = %q, want gateway-a.example.org", cfg.Gateway.APIHost)
	}
}

// TestCheckGatewayEnabled unit-tests loadGatewayConfigOrFatal's pure
// enabled check directly, so dropping the check fails a real test
// instead of needing a manual CLI run to notice.
func TestCheckGatewayEnabled(t *testing.T) {
	dir := t.TempDir()
	path := writeGatewayTestConfig(t, dir, "gateway-a.example.org", "")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := checkGatewayEnabled(cfg, path); err != nil {
		t.Errorf("gateway enabled: unexpected error: %v", err)
	}

	cfg.Gateway.Enabled = false
	err = checkGatewayEnabled(cfg, path)
	if err == nil {
		t.Fatal("gateway disabled: want an error, got nil")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error does not name the config path %q: %v", path, err)
	}
}

func TestCmdGatewayInfo(t *testing.T) {
	dir := t.TempDir()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	wif := key.Wif()
	wantIdentity := fmt.Sprintf("%x", key.PubKey().Compressed())

	path := writeGatewayTestConfig(t, dir, "gateway-a.example.org", wif)

	out := captureStdout(t, func() {
		cmdGatewayInfo([]string{"-config", path})
	})

	if !strings.Contains(out, "Identity:     "+wantIdentity) {
		t.Errorf("expected identity %q in output:\n%s", wantIdentity, out)
	}
	if !strings.Contains(out, "API host:     gateway-a.example.org") {
		t.Errorf("expected api_host in output:\n%s", out)
	}
	if !strings.Contains(out, "Mesh URL:     wss://gateway-a.example.org/mesh") {
		t.Errorf("expected the TLS mesh URL on the API host, got:\n%s", out)
	}
	if !strings.Contains(out, "Overlay URL:  https://gateway-a.example.org") {
		t.Errorf("expected an https:// overlay URL, got:\n%s", out)
	}
	primaryLine := fmt.Sprintf("sudo anvil gateway peer add %s wss://gateway-a.example.org/mesh https://gateway-a.example.org", wantIdentity)
	fallbackLine := fmt.Sprintf("sudo anvil gateway peer add %s ws://gateway-a.example.org:8333 https://gateway-a.example.org", wantIdentity)
	if !strings.Contains(out, primaryLine) || !strings.Contains(out, fallbackLine) {
		t.Errorf("expected TLS and plaintext peer-add lines in output:\n%s", out)
	}
	if strings.Index(out, primaryLine) > strings.Index(out, fallbackLine) {
		t.Errorf("TLS form must be printed before the plaintext fallback:\n%s", out)
	}
}

func TestCmdGatewayInfoOmitsDisabledPlaintextFallback(t *testing.T) {
	dir := t.TempDir()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	path := writeGatewayTestConfig(t, dir, "gateway-a.example.org", key.Wif())
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.Replace(string(raw), `listen = "0.0.0.0:8333"`, `listen = ""`, 1))
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { cmdGatewayInfo([]string{"-config", path}) })
	if !strings.Contains(out, "wss://gateway-a.example.org/mesh") || strings.Contains(out, "Plaintext fallback") {
		t.Fatalf("gateway info should print only the live TLS form when node.listen is empty:\n%s", out)
	}
}

func TestPrintGatewayUsageMentionsAllSubcommands(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = w
	printGatewayUsage()
	os.Stderr = oldStderr
	_ = w.Close()
	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	out := string(buf[:n])

	for _, want := range []string{"site add", "site remove", "site list", "site limits", "peer add", "peer remove", "peer list", "info"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage text missing %q:\n%s", want, out)
		}
	}
}

package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

func printedFinal(mode string, layout guidedLayout) string {
	var out bytes.Buffer
	showFinal(guidedDeps{out: &out}, mode, layout, "public-identity", "1FundingAddress", guidedSyncResult{synced: true})
	return out.String()
}

func copyTestLayout() guidedLayout {
	return guidedLayout{
		configPath: "/etc/anvil/node-a.toml", envPath: "/etc/anvil/node-a.env",
		statusURL: "http://127.0.0.1:9333/status", displayStatus: "http://127.0.0.1:9333/status",
		apiBase: "http://127.0.0.1:9333", explorerHost: "node.example", meshPort: "8333", apiPort: "9333",
		nodeName: "anvil-1a2b3c4d",
	}
}

func TestGuidedFinalCopyGatewayHasNoClaimFundsStep(t *testing.T) {
	layout := copyTestLayout()
	layout.explorerURL = "https://node.example/explorer"
	gateway := printedFinal("gateway", layout)
	for _, banned := range []string{"LAST STEP", "Claim your funds", "/wallet/scan", "anvil wallet scan"} {
		if strings.Contains(gateway, banned) {
			t.Fatalf("gateway copy contains %q", banned)
		}
	}
	if !strings.Contains(gateway, "https://node.example/explorer") || strings.Contains(gateway, "http://node.example:9333/explorer") {
		t.Fatalf("gateway copy does not print the https explorer URL:\n%s", gateway)
	}
	standard := printedFinal("standard", copyTestLayout())
	for _, want := range []string{"LAST STEP: Claim your funds", "sudo anvil wallet scan", "http://node.example:9333/explorer"} {
		if !strings.Contains(standard, want) {
			t.Fatalf("standard copy lacks %q", want)
		}
	}
}

func TestGuidedStepsAreNumberedWithoutAGap(t *testing.T) {
	var out bytes.Buffer
	deps := guidedDeps{out: &out, stepTotal: 3, poll: func(string, time.Duration) (int, error) { return 942001, nil }, sleep: func(time.Duration) {}, maxWait: time.Second}
	showInstallStart(deps)
	showIdentity(deps, "/etc/anvil/node-a.env", "public-identity", true)
	showHeaderProgress(deps, "http://127.0.0.1:9333/status", "http://127.0.0.1:9333/status")
	for _, want := range []string{"STEP 1 of 3", "STEP 2 of 3", "STEP 3 of 3: Syncing Block Headers"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("gateway steps lack %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "of 4") || strings.Contains(out.String(), "STEP 4") {
		t.Fatal("gateway steps still mention four steps")
	}
}

func TestGuidedRenameCopyFollowsHowTheNameWasSet(t *testing.T) {
	const command = `sudo anvil config set -config /etc/anvil/node-a.toml --base 'node.name="<new name>"'`
	auto := printedFinal("standard", copyTestLayout())
	if !strings.Contains(auto, "auto-named") || !strings.Contains(auto, command) || strings.Contains(auto, "sed -i") {
		t.Fatalf("auto-named copy wrong:\n%s", auto)
	}
	named := copyTestLayout()
	named.nodeName, named.nameFromEnv = "my.gate|way", true
	got := printedFinal("standard", named)
	if strings.Contains(got, "auto-named") || !strings.Contains(got, "ANVIL_NAME") || !strings.Contains(got, command) || strings.Contains(got, "sed -i") {
		t.Fatalf("env-named copy wrong:\n%s", got)
	}
	if !strings.Contains(got, "sudo systemctl restart anvil-a") {
		t.Fatal("the restart step is missing after the rename command")
	}
}

func TestGuidedExplorerURLUsesHTTPSWhenTLSIsConfigured(t *testing.T) {
	cfg := func(gateway bool, cert string) *config.Config {
		c := &config.Config{}
		c.Gateway.Enabled, c.Gateway.HTTPSListen = gateway, ":443"
		c.API.TLSCert, c.API.TLSKey = cert, cert
		return c
	}
	for _, tc := range []struct {
		name string
		cfg  *config.Config
		want string
	}{
		{"gateway", cfg(true, ""), "https://node.example/explorer"},
		{"api tls", cfg(false, "/c.pem"), "https://node.example:9333/explorer"},
		{"plain", cfg(false, ""), "http://node.example:9333/explorer"},
	} {
		if got := guidedExplorerURL(tc.cfg, "node.example", "9333"); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	c := cfg(true, "")
	c.Gateway.HTTPSListen = ":8443"
	if got := guidedExplorerURL(c, "node.example", "9333"); got != "https://node.example:8443/explorer" {
		t.Errorf("gateway on a custom port: %s", got)
	}
}

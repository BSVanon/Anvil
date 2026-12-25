package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// source returns a file of this package for the wiring checks below.
func wiringSource(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// inOrder fails unless every needle appears in src, each after the one
// before it.
func inOrder(t *testing.T, file, src string, needles ...string) {
	t.Helper()
	at := 0
	for _, needle := range needles {
		i := strings.Index(src[at:], needle)
		if i < 0 {
			t.Fatalf("%s: %q is missing or out of order", file, needle)
		}
		at += i + len(needle)
	}
}

// TestDoctorCountsTheNetChecksAsIssues: the text doctor configures
// netguard right after it loads the config and adds the Outbound Network
// section's issue count to its total. (The count itself is covered by
// TestDoctorNetWarningsCountAsIssues; this pins the call that uses it.)
func TestDoctorCountsTheNetChecksAsIssues(t *testing.T) {
	inOrder(t, "doctor.go", wiringSource(t, "doctor.go"),
		`cfg, err := config.Load(options.configPath)`,
		`pass("config loaded from %s", options.configPath)`,
		`mustConfigureNetwork(cfg)`,
		`issues += doctorNetChecks(cfg)`,
	)
}

// TestEveryDialingEntryPointConfiguresNetguardFirst: each entry point that
// dials loads its config, configures netguard, and only then dials.
func TestEveryDialingEntryPointConfiguresNetguardFirst(t *testing.T) {
	inOrder(t, "header_wire.go", wiringSource(t, "header_wire.go"),
		`cfg, err := config.Load(*configPath)`, `mustConfigureNetwork(cfg)`, `go checkForUpdate(logger, cfg.Upgrade.Discovery)`)
	inOrder(t, "doctor_report.go", wiringSource(t, "doctor_report.go"),
		`cfg, err := config.Load(configPath)`, `mustConfigureNetwork(cfg)`, `doctor.Collect(`)
	inOrder(t, "release_chain_policy.go", wiringSource(t, "release_chain_policy.go"),
		`cfg, err := config.Load(configPath)`, `configureNetwork(cfg)`)

	upgrade := wiringSource(t, "upgrade.go")
	inOrder(t, "upgrade.go", upgrade, `if len(args) > 0 && args[0] == "auto"`, `configureNetworkForCLI("")`, `cmdUpgradeAuto(args[1:])`)
	inOrder(t, "upgrade.go", upgrade, `if *healthTimeout <= 0`, `configureNetworkForCLI(*configPath)`, `if *fromChain != ""`, `upgradeFromChain(`)
	inOrder(t, "upgrade.go", upgrade, `configureNetworkForCLI(*configPath)`, `resolveLatestManualRelease(*configPath, current)`)
	inOrder(t, "upgrade.go", upgrade, `configureNetworkForCLI(*configPath)`, `resolveRelease(*version)`)
	inOrder(t, "release_chain_verify.go", wiringSource(t, "release_chain_verify.go"),
		`txsource.ValidTxid(txid)`, `configureNetworkForCLI("")`, `productionChainVerifyDeps()`)
	inOrder(t, "release_chain_publish.go", wiringSource(t, "release_chain_publish.go"),
		`parsePublishOptions(args)`, `configureNetworkForCLI(opts.configPath)`, `trustedHTTP(0)`)
	inOrder(t, "gateway_cli_sites.go", wiringSource(t, "gateway_cli_sites.go"),
		`loadGatewayConfigOrFatal(opts.configPath)`, `configureNetworkForCLI(networkConfigPath)`, `gatewaySiteList(`)
}

// TestConfigureNetworkAppliesTheNetSection: configureNetwork hands the [net]
// settings to netguard.Configure, so the process network follows the config.
func TestConfigureNetworkAppliesTheNetSection(t *testing.T) {
	netguard.ResetForTest(t)
	cfg := loadNetConfig(t, "[net]\nproxy_mode = 'all'\nproxy = 'socks5h://127.0.0.1:9050'\n")
	if err := configureNetwork(cfg); err != nil {
		t.Fatal(err)
	}
	if netguard.LocalDNSAllowed() {
		t.Fatal("net.proxy_mode all did not reach netguard")
	}
	if err := configureNetwork(nil); err != nil {
		t.Fatalf("configureNetwork(nil) = %v, want nil", err)
	}
}

// TestConfigureNetworkWithAnUnusableProxyRefusesAndNeverDialsDirect: when an
// ignored settings overlay asked for proxying with a proxy that cannot be
// used, configureNetwork leaves the node on that mode with no proxy, so a
// connection that needs the proxy is refused with the fixed proxy error and
// none is made direct.
func TestConfigureNetworkWithAnUnusableProxyRefusesAndNeverDialsDirect(t *testing.T) {
	netguard.ResetForTest(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	cfg := loadNetConfig(t, "")
	cfg.Net.ProxyMode, cfg.Net.ProxyUnusable = "all", true
	if err := configureNetwork(cfg); err != nil {
		t.Fatalf("an unusable proxy must not refuse the boot: %v", err)
	}
	client := &http.Client{Transport: netguard.TrustedTransport(netguard.Options{})}
	_, err := client.Get(srv.URL)
	if !errors.Is(err, netguard.ErrProxyRequired) {
		t.Fatalf("err = %v, want the fixed proxy error", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the server received %d direct requests", hits.Load())
	}
}

// TestDoctorSaysTheProxySettingsCannotBeUsed: doctor shows the unusable-proxy
// state in plain words and names no proxy.
func TestDoctorSaysTheProxySettingsCannotBeUsed(t *testing.T) {
	cfg := loadNetConfig(t, "")
	cfg.Net.ProxyMode, cfg.Net.ProxyUnusable = "all", true
	_, results := doctorNetReport(cfg, func(string) error { return nil })
	result := netResult(t, results, "net.proxy_mode")
	if result.Status != doctor.StatusWarn || !strings.Contains(result.Summary, "cannot be used") {
		t.Fatalf("net.proxy_mode = %+v, want a warning that the proxy settings cannot be used", result)
	}
	if answering := netResult(t, results, "net.proxy_answering"); answering.Status != doctor.StatusSkipped {
		t.Fatalf("net.proxy_answering = %+v, want skipped", answering)
	}
}

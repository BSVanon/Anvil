package main

import (
	"os"
	"strings"
	"testing"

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
		`cfg, err := config.Load(*configPath)`, `mustConfigureNetwork(cfg)`, `go checkForUpdate(logger)`)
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

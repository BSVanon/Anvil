package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	goSdkOverlay "github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

func testnetConfig(t *testing.T, extra string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("[bsv]\nnetwork = \"testnet\"\n" + extra))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestTestnetInstallRendersTestnetTemplates: an install with
// --set bsv.network=testnet renders the testnet seeds, ARC URL and topic and
// no mainnet release default, and the result loads as a testnet node.
func TestTestnetInstallRendersTestnetTemplates(t *testing.T) {
	assignments := []string{`bsv.network="testnet"`}
	if got := deployNetwork(assignments); got != chainnet.Testnet {
		t.Fatalf("deployNetwork = %q", got)
	}
	if got := deployNetwork(nil); got != chainnet.Mainnet {
		t.Fatalf("deployNetwork(nil) = %q", got)
	}
	for _, mode := range []string{"standard", "gateway"} {
		plan, err := resolveDeployPlan(mode, "a", t.TempDir(), t.TempDir(), "/opt/anvil", "", "node-a", "", "api.example",
			gatewayDeployArgs{}, assignments)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		cfg, err := config.Parse([]byte(plan.configContent))
		if err != nil {
			t.Fatalf("%s rendered config: %v", mode, err)
		}
		p := chainnet.For(chainnet.Testnet)
		if cfg.BSV.ChainNetwork() != chainnet.Testnet || !slices.Contains(cfg.BSV.Nodes, p.P2PSeeds[0]) ||
			cfg.ARC.URL != p.ARCURL || !reflect.DeepEqual(cfg.Overlay.Topics, []string{p.DefaultTopic}) || cfg.API.ExplorerOrigin != "" {
			t.Fatalf("%s: testnet render %+v %q %v %q", mode, cfg.BSV.Nodes, cfg.ARC.URL, cfg.Overlay.Topics, cfg.API.ExplorerOrigin)
		}
		for _, mainnetOnly := range []string{"seed.bitcoinsv.io:8333", "arc.gorillapool.io", "anvil:mainnet", config.DefaultExplorerOrigin} {
			if strings.Contains(plan.configContent, mainnetOnly) {
				t.Fatalf("%s: testnet config names %q", mode, mainnetOnly)
			}
		}
	}
}

// TestTestnetGuidedInstallDropsTheReleaseSeed: the guided installer's
// default mesh seed is mainnet's release seed; a testnet install leaves it
// out so the operator names their own.
func TestTestnetGuidedInstallDropsTheReleaseSeed(t *testing.T) {
	answers := guidedAnswers{mode: "standard", seed: config.DefaultMeshSeed}
	main, err := applyGuidedAnswers(deployOptions{}, answers, false)
	if err != nil || main.seedPeer != config.DefaultMeshSeed {
		t.Fatalf("mainnet seed %q (%v)", main.seedPeer, err)
	}
	test, err := applyGuidedAnswers(deployOptions{setAssignments: []string{`bsv.network="testnet"`}}, answers, false)
	if err != nil || test.seedPeer != "" {
		t.Fatalf("testnet seed %q (%v)", test.seedPeer, err)
	}
}

// TestTestnetOverlayAndTrackersFollowTheTable: the overlay preset and the
// default SHIP/SLAP trackers are the node's network's, so a testnet node
// never reaches mainnet trackers by default and the reverse.
func TestTestnetOverlayAndTrackersFollowTheTable(t *testing.T) {
	test := testnetConfig(t, "")
	if overlayNetworkFromBSV(test) != goSdkOverlay.NetworkTestnet {
		t.Fatal("testnet overlay preset is not testnet")
	}
	ship, slap := resolveFederationTrackers(test, nil)
	if !reflect.DeepEqual(ship, lookup.DEFAULT_TESTNET_SLAP_TRACKERS) || !reflect.DeepEqual(slap, lookup.DEFAULT_TESTNET_SLAP_TRACKERS) {
		t.Fatalf("testnet trackers %v %v", ship, slap)
	}
	main, err := config.Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if overlayNetworkFromBSV(main) != goSdkOverlay.NetworkMainnet {
		t.Fatal("mainnet overlay preset changed")
	}
	ship, slap = resolveFederationTrackers(main, nil)
	if !reflect.DeepEqual(ship, lookup.DEFAULT_SLAP_TRACKERS) || !reflect.DeepEqual(slap, lookup.DEFAULT_SLAP_TRACKERS) {
		t.Fatalf("mainnet trackers %v %v", ship, slap)
	}
}

// TestTestnetDoctorNamesProvidersOff: on testnet the bsv.network row warns
// naming each default with no confirmed testnet endpoint; an operator base
// turns that provider on; the row is absent on mainnet.
func TestTestnetDoctorNamesProvidersOff(t *testing.T) {
	results := doctorNetworkResults(testnetConfig(t, ""))
	if len(results) != 1 || results[0].ID != doctor.NetworkID || results[0].Status != doctor.StatusWarn ||
		!reflect.DeepEqual(results[0].Fields["providers_off"], []string{"bsv-broadcaster", "bananablocks"}) {
		t.Fatalf("testnet row %+v", results)
	}
	results = doctorNetworkResults(testnetConfig(t, `[arc]
broadcasters = [{kind = "arc", url = "https://arc.example"}, {kind = "bsv-broadcaster", url = "https://broadcast.example"}]
[providers]
bananablocks_url = "https://banana.example"
`))
	if len(results) != 1 || results[0].Status != doctor.StatusOK || len(results[0].Fields["providers_off"].([]string)) != 0 {
		t.Fatalf("testnet row with operator bases %+v", results)
	}
	main, err := config.Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := doctorNetworkResults(main); len(got) != 0 {
		t.Fatalf("mainnet row %+v", got)
	}
}

// TestTestnetNodeRefusesAMainnetDataDir starts the real daemon as a testnet
// node on a data dir that already holds mainnet chain state (a header store
// directory and no network record): it exits before any store opens or any
// outbound call, naming the refusal.
func TestTestnetNodeRefusesAMainnetDataDir(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a node subprocess")
	}
	node := newBootNode(t, "testnet-on-mainnet", "")
	raw, err := os.ReadFile(node.configPath)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	doc = replaceConfigValue(t, doc, "bsv", "nodes", `["127.0.0.1:1"]`)
	doc = setOrInsertConfigValue(t, doc, "bsv", "network", `"testnet"`)
	doc = setOrInsertConfigValue(t, doc, "bsv", "default_seeds", "false")
	doc = replaceConfigValue(t, doc, "arc", "url", `"https://arc.example"`)
	doc = replaceConfigValue(t, doc, "overlay", "topics", `["app:test"]`)
	doc = replaceConfigValue(t, doc, "upgrade", "discovery_address", `""`)
	if err := os.WriteFile(node.configPath, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(environmentWithout("ANVIL_TEST_RUN_MAIN", "ANVIL_TEST_CONFIG", "ANVIL_IDENTITY_WIF"),
		"ANVIL_TEST_RUN_MAIN=1", "ANVIL_TEST_CONFIG="+node.configPath, "ANVIL_IDENTITY_WIF="+node.wif)
	done := make(chan []byte, 1)
	go func() { out, _ := cmd.CombinedOutput(); done <- out }()
	var out []byte
	select {
	case out = <-done:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the testnet node kept running on a mainnet data dir")
	}
	const mismatch = "node data directory belongs to another network. Check bsv.network and use a matching node.data_dir"
	if cmd.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), mismatch) ||
		!strings.Contains(string(out), "error_class=network_mismatch") {
		t.Fatalf("exit without the data-dir refusal:\n%s", lastLines(string(out)))
	}
	if _, err := os.Stat(filepath.Join(node.dataDir, chainnet.MarkerFile)); !os.IsNotExist(err) {
		t.Fatalf("the refused start wrote a network record: %v", err)
	}
}

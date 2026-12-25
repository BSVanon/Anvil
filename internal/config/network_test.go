package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

func TestNetworkKeyDefaultsToMainnetAndRefusesOtherValues(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BSV.Network != "" || cfg.BSV.ChainNetwork() != chainnet.Mainnet {
		t.Fatalf("unset network is %q / %q", cfg.BSV.Network, cfg.BSV.ChainNetwork())
	}
	if cfg, err := Parse([]byte("[bsv]\nnetwork = \"mainnet\"\n")); err != nil || cfg.BSV.ChainNetwork() != chainnet.Mainnet {
		t.Fatalf("mainnet: %v", err)
	}
	for _, value := range []string{"regtest", "main", "Testnet", "stn"} {
		_, err := Parse([]byte("[bsv]\nnetwork = \"" + value + "\"\n"))
		if !errors.Is(err, chainnet.ErrUnknownNetwork) || err.Error() != chainnet.ErrUnknownNetwork.Error() {
			t.Fatalf("network %q: %v", value, err)
		}
	}
}

func TestTestnetSelectsTheTestnetTable(t *testing.T) {
	cfg, err := Parse([]byte("[bsv]\nnetwork = \"testnet\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	p := chainnet.For(chainnet.Testnet)
	if cfg.BSV.ChainNetwork() != chainnet.Testnet || cfg.Chain().Network != chainnet.Testnet {
		t.Fatalf("network %q", cfg.BSV.ChainNetwork())
	}
	if !reflect.DeepEqual(cfg.BSV.Nodes, p.P2PSeeds) {
		t.Fatalf("nodes %v, want %v", cfg.BSV.Nodes, p.P2PSeeds)
	}
	if len(cfg.BSV.HeaderFallbackPeers) != 0 {
		t.Fatalf("header fallback peers %v, want none", cfg.BSV.HeaderFallbackPeers)
	}
	if cfg.ARC.URL != p.ARCURL || cfg.ARC.SecondaryURL != "" || cfg.API.ExplorerPublisher != "" || cfg.Upgrade.DiscoveryAddress != "" {
		t.Fatalf("arc %q/%q publisher %q discovery %q", cfg.ARC.URL, cfg.ARC.SecondaryURL, cfg.API.ExplorerPublisher, cfg.Upgrade.DiscoveryAddress)
	}
	if !reflect.DeepEqual(cfg.Overlay.Topics, []string{"anvil:testnet"}) {
		t.Fatalf("topics %v", cfg.Overlay.Topics)
	}
	want := []BroadcasterConfig{
		{Kind: txrelay.BroadcasterARC, URL: p.ARCURL},
		{Kind: txrelay.BroadcasterWhatsOnChain, URL: p.WhatsOnChainURL},
		{Kind: txrelay.BroadcasterBitails, URL: p.BitailsURL},
	}
	if !reflect.DeepEqual(cfg.ARC.Broadcasters, want) {
		t.Fatalf("broadcasters %+v, want %+v (no unconfirmed testnet endpoint)", cfg.ARC.Broadcasters, want)
	}
}

func TestTestnetKeysStillOverride(t *testing.T) {
	cfg, err := Parse([]byte(`[bsv]
network = "testnet"
nodes = ["127.0.0.1:18333"]
default_seeds = false
[arc]
url = "https://arc.example"
[providers]
whatsonchain_url = "https://woc.example/v1/bsv/test"
bananablocks_url = "https://banana.example"
[overlay]
topics = ["app:test"]
[upgrade]
discovery = "hosted"
discovery_address = "mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn"
`))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.BSV.Nodes, []string{"127.0.0.1:18333"}) || cfg.ARC.URL != "https://arc.example" ||
		cfg.Providers.WhatsOnChainURL != "https://woc.example/v1/bsv/test" || !reflect.DeepEqual(cfg.Overlay.Topics, []string{"app:test"}) ||
		cfg.Upgrade.DiscoveryAddress != "mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn" {
		t.Fatalf("overrides lost: %+v %+v %+v", cfg.BSV.Nodes, cfg.ARC.URL, cfg.Providers)
	}
	last := cfg.ARC.Broadcasters[len(cfg.ARC.Broadcasters)-1]
	if last.Kind != txrelay.BroadcasterBananaBlocks || last.URL != "https://banana.example" {
		t.Fatalf("an operator base for a provider off on testnet turns it on: %+v", cfg.ARC.Broadcasters)
	}
}

func TestOtherNetworkValuesAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		doc  string
		want error
	}{
		"mainnet seed on testnet":     {"[bsv]\nnetwork = \"testnet\"\nnodes = [\"seed.bitcoinsv.io:8333\"]\n", errOtherNetworkSeed},
		"mainnet arc on testnet":      {"[bsv]\nnetwork = \"testnet\"\n[arc]\nurl = \"https://arc.gorillapool.io/\"\n", errOtherNetworkEndpoint},
		"mainnet woc on testnet":      {"[bsv]\nnetwork = \"testnet\"\n[providers]\nwhatsonchain_url = \"https://api.whatsonchain.com/v1/bsv/main\"\n", errOtherNetworkEndpoint},
		"mainnet taal on testnet":     {"[bsv]\nnetwork = \"testnet\"\n[arc]\ntaal_url = \"https://arc.taal.com\"\n", errOtherNetworkEndpoint},
		"mainnet topic on testnet":    {"[bsv]\nnetwork = \"testnet\"\n[overlay]\ntopics = [\"anvil:mainnet\"]\n", errOtherNetworkTopic},
		"mainnet mesh seed":           {"[bsv]\nnetwork = \"testnet\"\n[mesh]\nseeds = [\"" + DefaultMeshSeed + "\"]\n", errOtherNetworkRelease},
		"mainnet header peer":         {"[bsv]\nnetwork = \"testnet\"\nheader_fallback_peers = [\"" + DefaultHeaderFallbackPeer + "\"]\n", errOtherNetworkRelease},
		"mainnet explorer on testnet": {"[bsv]\nnetwork = \"testnet\"\n[api]\nexplorer_origin = \"" + DefaultExplorerOrigin + "\"\n", errOtherNetworkRelease},
	} {
		_, err := Parse([]byte(tc.doc))
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	_, err := Parse([]byte("[bsv]\nnetwork = \"testnet\"\n[upgrade]\ndiscovery_address = \"" + DefaultReleaseDiscoveryAddress + "\"\n"))
	if err == nil || err.Error() != "upgrade.discovery_address must be a testnet P2PKH address" {
		t.Fatalf("mainnet discovery address on testnet: %v", err)
	}
	_, err = Parse([]byte("[upgrade]\ndiscovery_address = \"mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn\"\n"))
	if err == nil || err.Error() != "upgrade.discovery_address must be a mainnet P2PKH address" {
		t.Fatalf("testnet discovery address on mainnet: %v", err)
	}
	if _, err := Parse([]byte("[bsv]\nnetwork = \"testnet\"\n[upgrade]\ndiscovery = \"chain\"\n")); err == nil {
		t.Fatal("chain discovery with no testnet discovery address was accepted")
	}
}

func TestLoadSetsTheProcessNetwork(t *testing.T) {
	t.Cleanup(func() { chainnet.SetActive(chainnet.Mainnet) })
	dir := t.TempDir()
	path := filepath.Join(dir, "anvil.toml")
	doc := "[node]\ndata_dir = \"" + filepath.ToSlash(dir) + "\"\n[bsv]\nnetwork = \"testnet\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if !chainnet.IsTestnet() {
		t.Fatal("Load did not set the process network")
	}
}

func TestTestnetBroadcasterWithNoEndpointNeedsAURL(t *testing.T) {
	_, err := Parse([]byte("[bsv]\nnetwork = \"testnet\"\n[arc]\nbroadcasters = [{kind = \"bananablocks\"}]\n"))
	if err == nil || err.Error() != `[arc] broadcasters entry 1 kind "bananablocks" requires url` {
		t.Fatalf("testnet bananablocks with no base: %v", err)
	}
	cfg, err := Parse([]byte("[arc]\nbroadcasters = [{kind = \"bananablocks\"}]\n"))
	if err != nil || cfg.ARC.Broadcasters[0].URL != defaultBananaBlocksURL {
		t.Fatalf("mainnet bananablocks default: %v %+v", err, cfg)
	}
}

// The hard rule: a mainnet node refuses nothing that loaded before the network
// key existed, so these five values (all accepted by the previous release) load
// on mainnet, with the value kept, from the base file and from the settings
// overlay (which must not be dropped). The same values still refuse on testnet
// (TestOtherNetworkValuesAreRefused covers the other direction's values).
func TestMainnetRefusesNothingThatLoadedBefore(t *testing.T) {
	values := map[string]struct {
		doc   string
		check func(*Config) bool
	}{
		"topic":   {"[overlay]\ntopics = [\"anvil:testnet\"]\n", func(c *Config) bool { return reflect.DeepEqual(c.Overlay.Topics, []string{"anvil:testnet"}) }},
		"woc":     {"[providers]\nwhatsonchain_url = \"https://api.whatsonchain.com/v1/bsv/test\"\n", func(c *Config) bool { return c.Providers.WhatsOnChainURL == "https://api.whatsonchain.com/v1/bsv/test" }},
		"bitails": {"[providers]\nbitails_url = \"https://test-api.bitails.io/\"\n", func(c *Config) bool { return c.Providers.BitailsURL == "https://test-api.bitails.io/" }},
		"arc":     {"[arc]\nurl = \"https://arc-test.taal.com\"\n", func(c *Config) bool { return c.ARC.URL == "https://arc-test.taal.com" }},
		"seed":    {"[bsv]\nnodes = [\"testnet-seed.bitcoinsv.io:18333\"]\n", func(c *Config) bool { return slices.Contains(c.BSV.Nodes, "testnet-seed.bitcoinsv.io:18333") }},
	}
	for name, tc := range values {
		cfg, err := Parse([]byte(tc.doc))
		if err != nil || !tc.check(cfg) || cfg.BSV.ChainNetwork() != chainnet.Mainnet {
			t.Errorf("%s: parse on mainnet: %v", name, err)
		}
		// The same value from the settings overlay is applied, not dropped.
		path := writeSettingsFixture(t, "\n[content]\nserve = \"off\"\n", tc.doc+"[content]\nserve = \"all\"\n")
		loaded, err := Load(path)
		if err != nil || loaded.Content.Serve != "all" || !tc.check(loaded) {
			t.Errorf("%s: overlay dropped or refused on mainnet: %v", name, err)
		}
		for _, w := range loaded.Warnings {
			if strings.Contains(w, "settings") {
				t.Errorf("%s: overlay warning on mainnet: %q", name, w)
			}
		}
	}
	for name, doc := range map[string]string{
		"mainnet seed": "[bsv]\nnetwork = \"testnet\"\nnodes = [\"seed.bitcoinsv.io:8333\"]\n",
		"mainnet woc":  "[bsv]\nnetwork = \"testnet\"\n[providers]\nwhatsonchain_url = \"https://api.whatsonchain.com/v1/bsv/main\"\n",
		"topic":        "[bsv]\nnetwork = \"testnet\"\n[overlay]\ntopics = [\"anvil:mainnet\"]\n",
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: still accepted on testnet", name)
		}
	}
}

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

// The mainnet golden files in testdata/network_golden were written by this
// test (ANVIL_WRITE_NETWORK_GOLDEN=1) on the tree before [bsv] network
// existed, so with the key unset the generated templates and the effective
// defaults must stay byte for byte what that tree produced.
const networkGoldenDir = "testdata/network_golden"

func networkGoldenCases(t *testing.T) map[string]string {
	t.Helper()
	gatewayArgs := gatewayDeployArgs{
		Peers:         []gatewayPeer{{PubKey: "02" + "11" + "aa" + "000000000000000000000000000000000000000000000000000000000000", MeshURL: "wss://peer.example/mesh", OverlayURL: "https://peer.example"}},
		APIIPs:        []string{"192.0.2.10"},
		ACMEAcceptTOS: true,
		ACMEEmail:     "ops@example.org",
	}
	cases := map[string]string{
		"standard_a.toml": renderConfig("a", "/var/lib/anvil/a", "", "golden-a", "", "/etc/anvil"),
		"standard_b.toml": renderConfig("b", "/var/lib/anvil/b", "wss://seed.example/mesh", "golden-b", "https://node.example", "/etc/anvil"),
		"gateway_a.toml":  renderGatewayConfig("a", "/var/lib/anvil/a", "/etc/anvil", "api.example", "golden-gw", gatewayArgs),
	}
	for name, doc := range map[string]string{"defaults.json": "", "standard_a_effective.json": cases["standard_a.toml"], "gateway_a_effective.json": cases["gateway_a.toml"]} {
		cfg, err := config.Parse([]byte(doc))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		view := map[string]any{
			"bsv_nodes": cfg.BSV.Nodes, "header_fallback_peers": cfg.BSV.HeaderFallbackPeers,
			"arc_url": cfg.ARC.URL, "arc_secondary_url": cfg.ARC.SecondaryURL, "broadcasters": cfg.ARC.Broadcasters,
			"providers": cfg.Providers, "upgrade": cfg.Upgrade, "topics": cfg.Overlay.Topics,
			"explorer_origin": cfg.API.ExplorerOrigin, "explorer_publisher": cfg.API.ExplorerPublisher,
			"mesh_seeds": cfg.Mesh.Seeds,
		}
		raw, err := json.MarshalIndent(view, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		cases[name] = string(raw) + "\n"
	}
	return cases
}

func TestMainnetTemplatesAndDefaultsMatchGolden(t *testing.T) {
	cases := networkGoldenCases(t)
	if os.Getenv("ANVIL_WRITE_NETWORK_GOLDEN") == "1" {
		if err := os.MkdirAll(networkGoldenDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range cases {
			if err := os.WriteFile(filepath.Join(networkGoldenDir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	for name, body := range cases {
		want, err := os.ReadFile(filepath.Join(networkGoldenDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if body != string(want) {
			t.Errorf("%s differs from the pre-network golden:\n--- got\n%s\n--- want\n%s", name, body, want)
		}
	}
}

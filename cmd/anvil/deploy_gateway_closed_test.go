package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BurntSushi/toml"
)

const gatewayClosedGoldenLine = "\nclosed = true # Require a configured member or class identity, even with no member peers."

func TestGatewayDeployKeepsExistingOpenConfig(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "node-a.toml")
	existing := renderGatewayConfig("a", root, root, "gateway.example.org", "gateway", gatewayDeployArgs{})
	if !strings.Contains(existing, gatewayClosedGoldenLine) {
		t.Fatal("new gateway template omitted the closed default")
	}
	existing = strings.Replace(existing, gatewayClosedGoldenLine, "", 1)
	if err := os.WriteFile(path, []byte(existing), 0640); err != nil {
		t.Fatal(err)
	}

	plan, err := resolveDeployPlan("gateway", "a", root, root, root, "", "gateway", "", "gateway.example.org", gatewayDeployArgs{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(plan.configContent))
	if err != nil || !cfg.Mesh.Closed || len(cfg.Mesh.AllowedPeers) != 0 {
		t.Fatalf("new gateway config must be closed with no members: cfg=%v, err=%v", cfg, err)
	}
	plan.unitPath = filepath.Join(root, "anvil-a.service")
	deployResolvedPlan(plan, root, false)
	got, err := os.ReadFile(path)
	if err != nil || string(got) != existing {
		t.Fatalf("existing gateway config changed: %q, err=%v", got, err)
	}
}

func TestGatewayPeerEditPreservesClosedAfterRemovingLastMember(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node-a.toml")
	body := renderGatewayConfig("a", dir, dir, "gateway.example.org", "gateway", gatewayDeployArgs{Peers: []gatewayPeer{goldenPeerA}})
	if err := os.WriteFile(path, []byte(body), 0640); err != nil {
		t.Fatal(err)
	}

	if err := applyGatewayPeers(path, func(peers []gatewayPeer) []gatewayPeer {
		if len(peers) != 1 || peers[0] != goldenPeerA {
			t.Fatalf("configured peers = %+v", peers)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Read the configured lists before the existing runtime header fallback is applied.
	var written config.Config
	if _, err := toml.DecodeFile(path, &written); err != nil {
		t.Fatal(err)
	}
	if !written.Mesh.Closed || len(written.Mesh.AllowedPeers)+len(written.Mesh.Seeds)+len(written.Overlay.NamedPeers)+len(written.BSV.HeaderFallbackPeers) != 0 {
		t.Fatalf("peer edit left closed=%v, members=%v, seeds=%v, named=%v, header=%v",
			written.Mesh.Closed, written.Mesh.AllowedPeers, written.Mesh.Seeds, written.Overlay.NamedPeers, written.BSV.HeaderFallbackPeers)
	}
}

func TestStandardRenderLeavesMeshOpen(t *testing.T) {
	directory := t.TempDir()
	rendered := renderConfig("a", directory, "", "standard", "", directory)
	if strings.Contains(rendered, "\nclosed =") {
		t.Fatal("standard template renders an explicit closed setting")
	}
	cfg, err := config.Parse([]byte(rendered))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mesh.Closed || len(cfg.Mesh.AllowedPeers) != 0 {
		t.Fatal("standard template produces a closed mesh")
	}
}

package api

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/gossip"
)

// closedMeshRow builds the features view of a node that loaded the base file
// body (inside the usual node and api tables) and the overlay text on disk now,
// started with startOverlay on disk when it is not empty.
// newProvenanceStore writes a base file that starts with base, so root-level
// dotted keys stay at the root, followed by the tables every node needs.
func newProvenanceStore(t *testing.T, base string) (*settings.Store, string, string) {
	t.Helper()
	dataDir := t.TempDir()
	path := filepath.Join(t.TempDir(), "node.toml")
	body := fmt.Sprintf("%s\n[node]\ndata_dir = %%q\n[api]\noperator_keys = []\n[content]\nserve = \"all\"\n", base)
	if err := os.WriteFile(path, []byte(fmt.Sprintf(body, dataDir)), 0o640); err != nil {
		t.Fatal(err)
	}
	return settings.NewStore(path, config.Config{}, func(raw []byte) (any, error) { return config.Parse(raw) }), path, dataDir
}

func closedMeshRow(t *testing.T, base, startOverlay, nowOverlay string) FeatureLine {
	t.Helper()
	store, path, dataDir := newProvenanceStore(t, base)
	overlayPath := filepath.Join(dataDir, settings.OverlayFileName)
	if startOverlay != "" {
		if err := os.WriteFile(overlayPath, []byte(startOverlay), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if nowOverlay != startOverlay {
		if err := os.WriteFile(overlayPath, []byte(nowOverlay), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manager := gossip.NewManager(gossip.ManagerConfig{Closed: cfg.Mesh.Closed, AllowedPeers: cfg.Mesh.AllowedPeers})
	t.Cleanup(manager.Stop)
	srv := NewServer(ServerConfig{AuthToken: "token", GossipMgr: manager, Admin: AdminConfig{Settings: store, MeshClosureSource: cfg.Mesh.ClosureSource()}})
	return featureByName(srv.features())["closed_mesh"]
}

func TestFeatureRowNamesTheRealSourceForEveryBaseSpelling(t *testing.T) {
	for name, base := range map[string]string{
		"canonical":             "[mesh]\nclosed = true\n",
		"table casing":          "[Mesh]\nclosed = true\n",
		"key casing":            "[mesh]\nClosed = true\n",
		"both casings":          "[MESH]\nCLOSED = true\n",
		"dotted key":            "mesh.closed = true\n",
		"quoted parts":          "\"mesh\".\"closed\" = true\n",
		"dotted key and casing": "Mesh.Closed = true\n",
	} {
		t.Run(name, func(t *testing.T) {
			line := closedMeshRow(t, base, "", "")
			if !line.On || line.Key != "mesh.closed" || line.Source != FeatureSourceConfig || line.PendingRestart {
				t.Fatalf("closed_mesh row = %+v, want on, mesh.closed from the config file", line)
			}
		})
	}
}

func TestFeatureRowIgnoresAQuotedDottedOverlayKey(t *testing.T) {
	// A quoted "mesh.closed" is one root key by that name; the decoder never
	// reads it as the nested setting, so it supplies nothing.
	base := "[mesh]\nclosed = true\n"
	if line := closedMeshRow(t, base, "", "\"mesh.closed\" = false\n"); !line.On || line.Source != FeatureSourceConfig || line.PendingRestart {
		t.Fatalf("after a quoted overlay key, row = %+v, want on from the config file with nothing pending", line)
	}
	if line := closedMeshRow(t, base, "\"mesh.closed\" = false\n", "\"mesh.closed\" = false\n"); !line.On || line.Source != FeatureSourceConfig || line.PendingRestart {
		t.Fatalf("started with a quoted overlay key, row = %+v, want on from the config file with nothing pending", line)
	}
	// Both layers set the nested key; replacing the overlay's with the quoted
	// key leaves the base controlling at the next start, so a restart is pending.
	line := closedMeshRow(t, base, "[mesh]\nclosed = true\n", "\"mesh.closed\" = true\n")
	if !line.On || line.Source != FeatureSourceOverride || !line.PendingRestart {
		t.Fatalf("after replacing the overlay's key with a quoted one, row = %+v, want running from the overlay with a restart pending", line)
	}
}

func TestFeatureRowsNameTheRealSourceOfOtherSettings(t *testing.T) {
	for name, tc := range map[string]struct{ base, overlay string }{
		"base casing":            {"[Mesh]\nUnlisted = true\n", ""},
		"canonical":              {"[mesh]\nunlisted = true\n", ""},
		"overlay canonical":      {"", "[mesh]\nunlisted = true\n"},
		"base with quoted decoy": {"[mesh]\nunlisted = true\n", "\"mesh.unlisted\" = false\n"},
	} {
		t.Run(name, func(t *testing.T) {
			store, _, dataDir := newProvenanceStore(t, tc.base)
			if tc.overlay != "" {
				if err := os.WriteFile(filepath.Join(dataDir, settings.OverlayFileName), []byte(tc.overlay), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
			line := featureByName(srv.features())["unlisted"]
			want := FeatureSourceConfig
			if name == "overlay canonical" {
				want = FeatureSourceOverride
			}
			if line.Key != "mesh.unlisted" || line.Source != want {
				t.Fatalf("unlisted row = %+v, want source %s", line, want)
			}
		})
	}
}

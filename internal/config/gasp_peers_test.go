package config

import (
	"os"
	"strings"
	"testing"
)

func TestGASPPeerScopeConfig(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Overlay.GASPPeers != "mesh" {
		t.Fatalf("default gasp_peers = %q, want mesh", cfg.Overlay.GASPPeers)
	}
	for _, scope := range []string{"mesh", "ship", "", "all", "SHIP"} {
		cfg, err := Parse([]byte("[overlay]\ngasp_peers = \"" + scope + "\"\n"))
		if scope == "mesh" || scope == "ship" {
			if err != nil {
				t.Errorf("gasp_peers = %q: %v", scope, err)
			} else if cfg.Overlay.GASPPeers != scope {
				t.Errorf("gasp_peers = %q parsed as %q", scope, cfg.Overlay.GASPPeers)
			}
		} else if err == nil || !strings.Contains(err.Error(), "overlay.gasp_peers") {
			t.Errorf("gasp_peers = %q: err = %v, want a validation error naming the key", scope, err)
		}
	}
}

func TestGASPPeerScopeIsDocumented(t *testing.T) {
	for _, item := range []struct{ path, want string }{
		{"../../docs/operator/settings.md", "`overlay.gasp_peers` | `\"mesh\"`"},
		{"../../anvil.example.toml", `gasp_peers = "mesh"`},
	} {
		doc, err := os.ReadFile(item.path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(doc), item.want) {
			t.Errorf("%s omits the overlay.gasp_peers default", item.path)
		}
	}
}

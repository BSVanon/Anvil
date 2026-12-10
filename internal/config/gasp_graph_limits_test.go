package config

import (
	"os"
	"strings"
	"testing"
)

func TestGASPGraphLimitsDefaultsAndRanges(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Overlay.GASPMaxGraphNodes != 256 || cfg.Overlay.GASPMaxGraphBytes != 32<<20 || cfg.Overlay.GASPPeerRequestsPerSec != 5 {
		t.Fatalf("defaults = %d nodes, %d bytes, %g requests/s; want 256, 32 MiB, 5", cfg.Overlay.GASPMaxGraphNodes, cfg.Overlay.GASPMaxGraphBytes, cfg.Overlay.GASPPeerRequestsPerSec)
	}
	for _, c := range []struct {
		key, val string
		ok       bool
	}{
		{"gasp_max_graph_nodes", "15", false}, {"gasp_max_graph_nodes", "4097", false},
		{"gasp_max_graph_nodes", "16", true}, {"gasp_max_graph_nodes", "4096", true},
		{"gasp_max_graph_bytes", "1048575", false}, {"gasp_max_graph_bytes", "67108865", false},
		{"gasp_max_graph_bytes", "1048576", true}, {"gasp_max_graph_bytes", "67108864", true},
		{"gasp_peer_requests_per_sec", "-0.1", false}, {"gasp_peer_requests_per_sec", "10000.1", false},
		{"gasp_peer_requests_per_sec", "0", true}, {"gasp_peer_requests_per_sec", "5.5", true},
	} {
		_, err := Parse([]byte("[overlay]\n" + c.key + " = " + c.val + "\n"))
		if c.ok && err != nil {
			t.Errorf("%s = %s: %v", c.key, c.val, err)
		}
		if !c.ok && (err == nil || !strings.Contains(err.Error(), "overlay."+c.key)) {
			t.Errorf("%s = %s: err = %v, want a range error naming the key", c.key, c.val, err)
		}
	}
}

func TestGASPGraphLimitsAreDocumented(t *testing.T) {
	for _, path := range []string{"../../docs/operator/settings.md", "../../anvil.example.toml"} {
		doc, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"gasp_max_graph_nodes", "gasp_max_graph_bytes", "gasp_peer_requests_per_sec"} {
			if !strings.Contains(string(doc), key) {
				t.Errorf("%s omits overlay.%s", path, key)
			}
		}
	}
}

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func loadTOML(t *testing.T, body string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "anvil.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestHeaderRulesEnforceSwitch: [bsv] header_rules_enforce is true unless a
// config sets it false, so a config written before the key existed keeps the
// header rules on.
func TestHeaderRulesEnforceSwitch(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"no [bsv] section", "[node]\nname = \"test\"\n", true},
		{"a [bsv] section without the key", "[bsv]\nnodes = [\"seed.bitcoinsv.io:8333\"]\nheader_fallback_disabled = false\n", true},
		{"explicit true", "[bsv]\nheader_rules_enforce = true\n", true},
		{"explicit false", "[bsv]\nheader_rules_enforce = false\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := loadTOML(t, tc.body).BSV.HeaderRulesEnforce; got != tc.want {
				t.Fatalf("header_rules_enforce = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestHeaderRulesEnforceOnInShippedConfigs: the v3.4.0 example config, which
// predates the key, and the current example, where it is commented out, both
// load with the rules on.
func TestHeaderRulesEnforceOnInShippedConfigs(t *testing.T) {
	for _, path := range []string{
		filepath.Join("testdata", "anvil-v3.4.0.example.toml"),
		filepath.Join("..", "..", "anvil.example.toml"),
	} {
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if !cfg.BSV.HeaderRulesEnforce {
			t.Fatalf("%s: header_rules_enforce = false, want true", path)
		}
	}
}

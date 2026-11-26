package config

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeProofConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "anvil.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// captureLog runs f with the standard logger writing to a buffer it returns,
// restoring the logger's previous settings after.
func captureLog(t *testing.T, f func()) string {
	t.Helper()
	var logs bytes.Buffer
	oldWriter, oldFlags, oldPrefix := log.Writer(), log.Flags(), log.Prefix()
	log.SetOutput(&logs)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
	})
	f()
	return logs.String()
}

func TestX402ProofSchemeDefaultsOff(t *testing.T) {
	cfg, err := Load(writeProofConfig(t, "[api]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API.X402ProofScheme {
		t.Fatal("x402 proof scheme defaulted on")
	}
}

func TestX402ProofSchemeTrueParsesAndWarnsOnce(t *testing.T) {
	var cfg *Config
	logs := captureLog(t, func() {
		var err error
		cfg, err = Load(writeProofConfig(t, "[api]\nx402_proof_scheme = true\n"))
		if err != nil {
			t.Fatal(err)
		}
	})
	if !cfg.API.X402ProofScheme {
		t.Fatal("x402_proof_scheme=true did not parse")
	}
	const warning = "x402: x402_proof_scheme is set to true; this node removed the deprecated X402-Proof scheme"
	if strings.Count(logs, warning) != 1 {
		t.Fatalf("removal warning count = %d: %q", strings.Count(logs, warning), logs)
	}
	if !strings.Contains(logs, "requests using that scheme now get the normal payment challenge") {
		t.Fatalf("warning did not describe what happens to those requests: %q", logs)
	}
}

// TestRemovedProofSchemeSettingsWarnOnceEach covers the other four settings
// the removed scheme left behind: x402_mint_burst, x402_mints_per_minute,
// nonce_pool_size and require_mempool. Each still parses, and each warns
// exactly once, naming its own key, when set to a non-default value.
func TestRemovedProofSchemeSettingsWarnOnceEach(t *testing.T) {
	for _, tc := range []struct {
		key, toml string
	}{
		{"x402_mint_burst", "x402_mint_burst = 7"},
		{"x402_mints_per_minute", "x402_mints_per_minute = 3"},
		{"nonce_pool_size", "nonce_pool_size = 5"},
		{"require_mempool", "require_mempool = true"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			var err error
			logs := captureLog(t, func() {
				_, err = Load(writeProofConfig(t, "[api]\n"+tc.toml+"\n"))
			})
			if err != nil {
				t.Fatal(err)
			}
			const removed = "this node removed the deprecated X402-Proof scheme, and the setting is ignored"
			warning := "x402: " + tc.key + " is set"
			if !strings.Contains(logs, warning) || !strings.Contains(logs, removed) {
				t.Fatalf("missing warning naming %s: %q", tc.key, logs)
			}
			if strings.Count(logs, "x402:") != 1 {
				t.Fatalf("%s warned %d times, want exactly 1: %q", tc.key, strings.Count(logs, "x402:"), logs)
			}
		})
	}
}

// TestConfigWithAllRemovedProofSchemeSettingsLoads: a config setting every
// one of the five removed-scheme keys at once still loads without error,
// each one still readable at the value it was set to (they do nothing, but
// are not rejected or silently dropped), and each warns once.
func TestConfigWithAllRemovedProofSchemeSettingsLoads(t *testing.T) {
	var cfg *Config
	logs := captureLog(t, func() {
		var err error
		cfg, err = Load(writeProofConfig(t, "[api]\n"+
			"x402_proof_scheme = true\n"+
			"x402_mint_burst = 7\n"+
			"x402_mints_per_minute = 3\n"+
			"nonce_pool_size = 5\n"+
			"require_mempool = true\n"))
		if err != nil {
			t.Fatal(err)
		}
	})
	fail := func() { t.Fatalf("a removed-scheme key did not parse: %+v", cfg.API) }
	if !cfg.API.X402ProofScheme {
		fail()
	}
	if cfg.API.X402MintBurst != 7 {
		fail()
	}
	if cfg.API.X402MintsPerMinute != 3 {
		fail()
	}
	if cfg.API.NoncePoolSize != 5 {
		fail()
	}
	if !cfg.API.RequireMempool {
		fail()
	}
	if n := strings.Count(logs, "x402:"); n != 5 {
		t.Fatalf("got %d removal warnings, want one for each of the five keys: %q", n, logs)
	}
}

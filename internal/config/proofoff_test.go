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

// TestLoadDoesNotWarnRemovedProofSchemeSettings: Load itself stays silent no
// matter how many of the five removed-scheme settings are at a non-default
// value — only the daemon-start path (cmd/anvil main) calls
// WarnRemovedProofSchemeSettings, once, after Load returns. Every other
// caller of Load (anvil token, anvil doctor, ...) must see no "x402:" lines
// from this.
func TestLoadDoesNotWarnRemovedProofSchemeSettings(t *testing.T) {
	logs := captureLog(t, func() {
		_, err := Load(writeProofConfig(t, "[api]\n"+
			"x402_proof_scheme = true\n"+
			"x402_mint_burst = 7\n"+
			"x402_mints_per_minute = 3\n"+
			"nonce_pool_size = 5\n"+
			"require_mempool = true\n"))
		if err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(logs, "x402:") {
		t.Fatalf("Load warned on its own: %q", logs)
	}
}

func TestX402ProofSchemeTrueParsesAndWarnsOnce(t *testing.T) {
	cfg, err := Load(writeProofConfig(t, "[api]\nx402_proof_scheme = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.API.X402ProofScheme {
		t.Fatal("x402_proof_scheme=true did not parse")
	}
	logs := captureLog(t, func() {
		WarnRemovedProofSchemeSettings(cfg)
	})
	const warning = "x402: x402_proof_scheme is set to true; this node removed the deprecated X402-Proof scheme"
	if strings.Count(logs, warning) != 1 {
		t.Fatalf("removal warning count = %d: %q", strings.Count(logs, warning), logs)
	}
	if !strings.Contains(logs, "requests using that header now get ERR_PROOF_PAYMENT_UNAVAILABLE instead of a challenge") {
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
			cfg, err := Load(writeProofConfig(t, "[api]\n"+tc.toml+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			logs := captureLog(t, func() {
				WarnRemovedProofSchemeSettings(cfg)
			})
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

// TestRemovedProofSchemeNegativeValuesLoadAndWarn: x402_mint_burst,
// x402_mints_per_minute and nonce_pool_size do nothing now, so a negative
// value for one of them must load like any other value for a removed
// setting — not stop startup the way a negative value for a key that still
// does something must (TestChangedConfigurationSectionsRejectInvalidValues,
// properties_release_failclosed_test.go). Each still warns once, the same
// as a positive non-default value (TestRemovedProofSchemeSettingsWarnOnceEach).
func TestRemovedProofSchemeNegativeValuesLoadAndWarn(t *testing.T) {
	for _, tc := range []struct {
		key, toml string
		get       func(*Config) int
	}{
		{"x402_mint_burst", "x402_mint_burst = -1", func(c *Config) int { return c.API.X402MintBurst }},
		{"x402_mints_per_minute", "x402_mints_per_minute = -1", func(c *Config) int { return c.API.X402MintsPerMinute }},
		{"nonce_pool_size", "nonce_pool_size = -1", func(c *Config) int { return c.API.NoncePoolSize }},
	} {
		t.Run(tc.key, func(t *testing.T) {
			cfg, err := Load(writeProofConfig(t, "[api]\n"+tc.toml+"\n"))
			if err != nil {
				t.Fatalf("a negative value for a removed setting stopped startup: %v", err)
			}
			if got := tc.get(cfg); got != -1 {
				t.Fatalf("%s = %d, want -1 (not rejected, not silently dropped)", tc.key, got)
			}
			logs := captureLog(t, func() {
				WarnRemovedProofSchemeSettings(cfg)
			})
			warning := "x402: " + tc.key + " is set"
			const removed = "this node removed the deprecated X402-Proof scheme, and the setting is ignored"
			if !strings.Contains(logs, warning) || !strings.Contains(logs, removed) {
				t.Fatalf("missing warning naming %s: %q", tc.key, logs)
			}
		})
	}
}

// TestConfigWithAllRemovedProofSchemeSettingsLoads: a config setting every
// one of the five removed-scheme keys at once still loads without error,
// each one still readable at the value it was set to (they do nothing, but
// are not rejected or silently dropped), and each warns once.
func TestConfigWithAllRemovedProofSchemeSettingsLoads(t *testing.T) {
	cfg, err := Load(writeProofConfig(t, "[api]\n"+
		"x402_proof_scheme = true\n"+
		"x402_mint_burst = 7\n"+
		"x402_mints_per_minute = 3\n"+
		"nonce_pool_size = 5\n"+
		"require_mempool = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	logs := captureLog(t, func() {
		WarnRemovedProofSchemeSettings(cfg)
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

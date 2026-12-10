package settings_test

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestParseAssignmentLiteralsAndBareStrings(t *testing.T) {
	tests := []struct {
		text        string
		wantLiteral string
	}{
		{"content.serve=all", `"all"`},
		{"content.cache_max_bytes=131072", `131072`},
		{"peers.seeds=[\"ws://one\", \"ws://two\"]", `["ws://one", "ws://two"]`},
		{"capabilities.custom=[{type=\"archive\", enabled=true}]", `[{type="archive", enabled=true}]`},
	}
	for _, test := range tests {
		assignment, err := settings.ParseAssignment(config.Config{}, test.text)
		if err != nil {
			t.Fatalf("ParseAssignment(%q): %v", test.text, err)
		}
		if assignment.Literal != test.wantLiteral {
			t.Errorf("ParseAssignment(%q).Literal = %q, want %q", test.text, assignment.Literal, test.wantLiteral)
		}
	}
}

func TestParseAssignmentRefusesUnknownAndMultiline(t *testing.T) {
	for _, text := range []string{"content.sevre=all", "content.serve=\"all\"\napi.rate_limit=1"} {
		_, err := settings.ParseAssignment(config.Config{}, text)
		if err == nil {
			t.Fatalf("ParseAssignment(%q) succeeded", text)
		}
	}
}

func TestReflectedPolicyTablesCoverConfig(t *testing.T) {
	if err := settings.ValidatePolicyCoverage(config.Config{}); err != nil {
		t.Fatal(err)
	}
	keys := settings.KnownKeys(config.Config{})
	foundServe, foundCacheBudget := false, false
	for _, key := range keys {
		if key.Name == "content.serve" {
			foundServe = true
		}
		if key.Name == "content.cache_max_bytes" {
			foundCacheBudget = true
		}
	}
	if !foundServe || !foundCacheBudget {
		t.Fatal("reflected keys do not include content cache settings")
	}
	if got := settings.Applies("api.operator_keys"); got != settings.AppliesNow {
		t.Fatalf("operator key applies = %q, want now", got)
	}
	if got := settings.Applies("storage.draining"); got != settings.AppliesNow {
		t.Fatalf("storage draining applies = %q, want now", got)
	}
	if got := settings.Applies("content.serve"); got != settings.AppliesRestart {
		t.Fatalf("content.serve applies = %q, want restart", got)
	}
	if got := settings.Applies("content.cache_max_bytes"); got != settings.AppliesRestart {
		t.Fatalf("content.cache_max_bytes applies = %q, want restart", got)
	}
	if strings.Contains(strings.Join(keyNames(keys), ","), "Warnings") {
		t.Fatal("untagged warning field was reflected")
	}
}

func TestReflectedKeysAndCoverageReactToFutureTags(t *testing.T) {
	type futureSection struct {
		Ordinary string `toml:"ordinary"`
	}
	type futureSchema struct {
		Future futureSection `toml:"future"`
	}
	keys := settings.KnownKeys(futureSchema{})
	if len(keys) != 1 || keys[0].Name != "future.ordinary" {
		t.Fatalf("future reflected keys = %#v", keys)
	}

	type unsafeSection struct {
		CacheFile string `toml:"cache_file"`
	}
	type unsafeSchema struct {
		Future unsafeSection `toml:"future"`
	}
	if err := settings.ValidatePolicyCoverage(unsafeSchema{}); err == nil || !strings.Contains(err.Error(), "future.cache_file") {
		t.Fatalf("future path-like key escaped coverage: %v", err)
	}
}

func keyNames(keys []settings.Key) []string {
	names := make([]string, len(keys))
	for i := range keys {
		names[i] = keys[i].Name
	}
	return names
}

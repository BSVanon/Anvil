package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

// Every feeds.* key is settable with `anvil config set` and shows in
// `anvil config show` as an overlay value that restarts the node.
func TestConfigSetAcceptsEveryFeedsKey(t *testing.T) {
	path := configCLIBase(t, "")
	values := map[string]string{
		"feeds.enabled":              "false",
		"feeds.max_feeds_per_owner":  "4",
		"feeds.max_members_per_feed": "10",
		"feeds.max_post_bytes":       "1024",
		"feeds.max_post_age_seconds": "3600",
		"feeds.max_posts_per_feed":   "50",
		"feeds.max_bytes_per_feed":   "2097152",
		"feeds.max_store_bytes":      "4194304",
	}
	for key, value := range values {
		out := captureStdout(t, func() {
			cmdConfig([]string{"set", "-config", path, key + "=" + value})
		})
		if !strings.Contains(out, `"applies": "restart"`) {
			t.Fatalf("set %s output = %q", key, out)
		}
	}
	show := captureStdout(t, func() { cmdConfig([]string{"show", "-config", path}) })
	var entries []settings.Entry
	if err := json.Unmarshal([]byte(show), &entries); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Key, "feeds.") && entry.Source == settings.SourceOverlay {
			seen[entry.Key] = strings.TrimSpace(strings.Trim(toText(entry.Value), `"`))
		}
	}
	for key, value := range values {
		if seen[key] != value {
			t.Errorf("%s = %q after set, want %q", key, seen[key], value)
		}
	}
}

// Feeds on with capbox off log one warning; feeds off logs none.
func TestFeedsWithoutCapboxWarnOnce(t *testing.T) {
	var lines []string
	logf := func(format string, args ...any) { lines = append(lines, format) }
	warnFeedsWithoutCapbox(false, logf)
	if len(lines) != 0 {
		t.Fatalf("warned with feeds off: %v", lines)
	}
	warnFeedsWithoutCapbox(true, logf)
	if len(lines) != 1 || !strings.Contains(lines[0], "capbox") {
		t.Fatalf("warning = %v", lines)
	}
}

func toText(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

// Every push.* key is settable with `anvil config set` and shows in
// `anvil config show` as an overlay value.
func TestConfigSetAcceptsEveryPushKey(t *testing.T) {
	path := configCLIBase(t, "")
	values := map[string]string{
		"push.enabled":               "false",
		"push.coalesce_seconds":      "60",
		"push.max_devices_per_owner": "4",
		"push.max_subscriptions":     "500",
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
		if strings.HasPrefix(entry.Key, "push.") && entry.Source == settings.SourceOverlay {
			seen[entry.Key] = strings.TrimSpace(strings.Trim(toText(entry.Value), `"`))
		}
	}
	for key, value := range values {
		if seen[key] != value {
			t.Errorf("%s = %q after set, want %q", key, seen[key], value)
		}
	}
}

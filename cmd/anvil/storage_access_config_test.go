package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestConfigSetStorageAccessRoundTrip(t *testing.T) {
	path := configCLIBase(t, "")
	key := "02" + strings.Repeat("cd", 32)
	for _, assignment := range []string{`storage.allow="listed"`, `storage.allowed_identities=["` + strings.ToUpper(key) + `"]`} {
		out := captureStdout(t, func() {
			cmdConfig([]string{"set", "-config", path, assignment})
		})
		if !strings.Contains(out, `"applies": "restart"`) {
			t.Fatalf("set %s output = %q", assignment, out)
		}
	}
	show := captureStdout(t, func() { cmdConfig([]string{"show", "-config", path}) })
	var entries []settings.Entry
	if err := json.Unmarshal([]byte(show), &entries); err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, entry := range entries {
		if entry.Key == "storage.allow" || entry.Key == "storage.allowed_identities" {
			got[entry.Key] = entry.Value
		}
	}
	if want := (map[string]any{"storage.allow": "listed", "storage.allowed_identities": []any{key}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("storage settings = %v, want %v", got, want)
	}
}

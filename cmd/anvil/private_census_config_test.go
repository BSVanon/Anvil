package main

import (
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestConfigSetAcceptsPrivateCensusFalse(t *testing.T) {
	path := configCLIBase(t, "")
	captureStdout(t, func() {
		cmdConfig([]string{"set", "-config", path, "mesh.private_census=false"})
	})
	show := captureStdout(t, func() { cmdConfig([]string{"show", "-config", path}) })
	var entries []settings.Entry
	if err := json.Unmarshal([]byte(show), &entries); err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Key == "mesh.private_census" {
			if enabled, ok := entry.Value.(bool); !ok || enabled || entry.Source != settings.SourceOverlay {
				t.Fatalf("mesh.private_census entry = %#v", entry)
			}
			return
		}
	}
	t.Fatal("config show omitted mesh.private_census")
}

package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// `anvil config show --changed` lists only keys that differ from the defaults,
// each with where it was set; a key written with its default value is left out.
func TestConfigShowChangedListsOnlyDifferences(t *testing.T) {
	path := configCLIBase(t, "\n[mesh]\nunlisted = true\n\n[content]\nserve = \"all\"\n\n[api]\nauth_token = \"do-not-print\"\n")
	captureStdout(t, func() { cmdConfig([]string{"set", "-config", path, "api.trust_proxy=true"}) })

	output := captureStdout(t, func() { cmdConfig([]string{"show", "-config", path, "--changed"}) })
	if strings.Contains(output, "do-not-print") {
		t.Fatalf("--changed leaked a secret: %s", output)
	}
	var entries []struct {
		Key    string `json:"key"`
		Source string `json:"source"`
	}
	if err := json.Unmarshal([]byte(output), &entries); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, entry := range entries {
		got[entry.Key] = entry.Source
	}
	if got["mesh.unlisted"] != "base" || got["api.trust_proxy"] != "overlay" || got["api.auth_token"] != "base" {
		t.Fatalf("changed keys = %v", got)
	}
	for _, key := range []string{"content.serve", "node.data_dir", "mesh.peer_exchange"} {
		if source, listed := got[key]; listed {
			t.Errorf("%s is at its default but listed (source %s)", key, source)
		}
	}
	if len(got) > 5 {
		t.Errorf("--changed listed %d keys: %v", len(got), got)
	}
}

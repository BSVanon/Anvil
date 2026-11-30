package settings_test

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestShowRedactsFreeFormAndBroadcasterAPIKeys(t *testing.T) {
	extra := `[capabilities]
custom = [{type="remote", api_key="custom-secret"}]

[arc]
[[arc.broadcasters]]
kind = "arc"
url = "https://broadcaster.example.invalid"
api_key = "broadcaster-secret"
`
	store, _, _ := newStore(t, extra)
	entries, err := store.Show()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"custom-secret", "broadcaster-secret"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("show leaked %q: %s", secret, encoded)
		}
	}
	if got := strings.Count(string(encoded), `"\u003cset\u003e"`); got < 2 {
		t.Fatalf("show redacted %d nested API keys, want 2: %s", got, encoded)
	}
}

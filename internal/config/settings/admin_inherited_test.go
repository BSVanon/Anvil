package settings_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestShowRedactsFreeFormWIFAndTLSKeySuffixes(t *testing.T) {
	store, _, _ := newStore(t, `[capabilities]
custom = [{type="remote", wallet_wif="private-wif", client_tls_key="private-tls"}]
`)
	entries, err := store.Show()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(entries)
	for _, secret := range []string{"private-wif", "private-tls"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("settings response leaked %q: %s", secret, raw)
		}
	}
	if got := strings.Count(string(raw), `\u003cset\u003e`); got < 2 {
		t.Fatalf("redacted suffix values = %d, want at least 2: %s", got, raw)
	}
}

func TestUpdateBaseRefusesUndeclaredDataDirChange(t *testing.T) {
	store, path, _ := newStore(t, "")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	err = store.UpdateBase([]string{"node.name"}, func(text string) (string, error) {
		return strings.Replace(text, "data_dir = ", "data_dir = \"/different\" # ", 1), nil
	})
	if err == nil || !strings.Contains(err.Error(), "node.data_dir is tied") {
		t.Fatalf("data_dir guard error = %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatal("refused base update changed the file")
	}
}

func TestPatchAppliesMultipleOverlayChangesAtomically(t *testing.T) {
	store, _, _ := newStore(t, "[content]\nserve = \"all\"\n")
	serve, _ := settings.ParseAssignment(config.Config{}, "content.serve=off")
	seeds, _ := settings.ParseAssignment(config.Config{}, `peers.seeds=["ws://new"]`)
	answers, err := store.Patch([]settings.Assignment{serve, seeds}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(answers) != 2 || answers[0].Applies != settings.AppliesRestart {
		t.Fatalf("patch answers = %#v", answers)
	}
	if entry, _ := store.Get("content.serve"); entry.Value != "off" || entry.Source != settings.SourceOverlay {
		t.Fatalf("content.serve entry = %#v", entry)
	}
}

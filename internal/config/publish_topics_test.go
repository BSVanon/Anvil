package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/publication"
)

func TestPublishTopicsValidation(t *testing.T) {
	valid := []byte("[node]\npublic_url = \"https://node.example\"\n[overlay]\npublish_topics = [\"tm_alpha\", \"ls_alpha\"]\n")
	cfg, err := Parse(valid)
	if err != nil {
		t.Fatalf("Parse(valid): %v", err)
	}
	if got, want := strings.Join(cfg.Overlay.PublishTopics, ","), "tm_alpha,ls_alpha"; got != want {
		t.Fatalf("publish_topics = %q, want %q", got, want)
	}

	for name, raw := range map[string][]byte{
		"missing public URL":   []byte("[overlay]\npublish_topics = [\"tm_alpha\"]\n"),
		"non-HTTPS public URL": []byte("[node]\npublic_url = \"http://node.example\"\n[overlay]\npublish_topics = [\"tm_alpha\"]\n"),
		"malformed topic":      []byte("[node]\npublic_url = \"https://node.example\"\n[overlay]\npublish_topics = [\"topic\"]\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(raw); err == nil {
				t.Fatal("Parse accepted invalid publish_topics configuration")
			}
		})
	}
}

func TestPublishTopicsRejectsNamesOutsideDiscoveryGrammar(t *testing.T) {
	for _, tc := range []struct {
		name, errorText string
	}{
		{"tm_example", ""},
		{"ls_example", ""},
		{"tm_x1", "valid for BRC-87 but outside the canonical discovery grammar, so it cannot be advertised"},
		{"tm_1abc", "outside the canonical discovery grammar"},
		{"tm_color_" + strings.Repeat("ab", 32) + "_0", "outside the canonical discovery grammar"},
		{"ls_color_" + strings.Repeat("ab", 32) + "_0", "outside the canonical discovery grammar"},
		{"tm_" + strings.Repeat("a", 232), "outside the canonical discovery grammar"},
		{"ls_" + strings.Repeat("a", 232), "outside the canonical discovery grammar"},
		{"tm_a__b", "not a valid tm_* or ls_* name"},
		{"tm_a_", "not a valid tm_* or ls_* name"},
		{"tm_", "not a valid tm_* or ls_* name"},
		{"TM_a", "not a valid tm_* or ls_* name"},
		{"tm_a-b", "not a valid tm_* or ls_* name"},
		{"tm_" + strings.Repeat("a", 233), "bad_name: name must follow BRC-87 and fit the 235-byte declaration file-name limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf("[node]\npublic_url = \"https://node.example\"\n[overlay]\npublish_topics = [%q]\n", tc.name)
			_, err := Parse([]byte(raw))
			if tc.errorText == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.errorText) {
				t.Fatalf("Parse = %v, want %q", err, tc.errorText)
			}
		})
	}
}

func TestLoadBytesWarnsWhenPublicationDeliveryIsOld(t *testing.T) {
	dir := t.TempDir()
	firstSeen := time.Now().Add(-2 * time.Hour)
	record := fmt.Sprintf(`{"version":2,"entries":[{"kind":"legacy_delivery","first_seen":%q,"trackers":[{"delivered":false}]}]}`, firstSeen.UTC().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, publication.JournalFileName), []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	raw := []byte("[node]\ndata_dir = \"" + dir + "\"\npublic_url = \"https://node.invalid\"\n[overlay]\nbuiltin_topics = []\npublish_topics = [\"tm_later\"]\n")
	cfg, err := LoadBytes(raw, dir+"/anvil.toml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(cfg.Warnings, "\n"), "pending for more than one hour") {
		t.Fatalf("warnings = %q, want pending publication delivery", cfg.Warnings)
	}
}

func TestPublishTopicsWarnWhenNameIsNotHosted(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/anvil.toml"
	raw := "[node]\ndata_dir = \"" + dir + "\"\npublic_url = \"https://node.example\"\n[overlay]\nbuiltin_topics = []\npublish_topics = [\"tm_later\"]\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(cfg.Warnings, "\n"), "tm_later") {
		t.Fatalf("warnings = %q, want missing published name", cfg.Warnings)
	}
}

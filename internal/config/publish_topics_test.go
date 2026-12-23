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

package config

import (
	"strings"
	"testing"
)

func TestCapboxDefaults(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Capbox != defaultCapboxConfig() {
		t.Fatalf("defaults = %+v", cfg.Capbox)
	}
	if !cfg.Capbox.Enabled || cfg.Capbox.RotationGraceSeconds != 600 {
		t.Fatalf("defaults = %+v", cfg.Capbox)
	}
}

func TestCapboxSettingsAndBounds(t *testing.T) {
	doc := strings.Join([]string{
		"[capbox]",
		"enabled = false",
		"rotation_grace_seconds = 0",
		"box_rate_per_minute = 5",
		`default_message_box = "jobs"`,
	}, "\n")
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Capbox.Enabled || cfg.Capbox.RotationGraceSeconds != 600 || cfg.Capbox.BoxRatePerMinute != 5 || cfg.Capbox.DefaultMessageBox != "jobs" {
		t.Fatalf("parsed = %+v", cfg.Capbox)
	}
	for _, bad := range []string{
		"rotation_grace_seconds = -1",
		"rotation_grace_seconds = 604801",
		"max_boxes_per_owner = 0",
		"owner_max_bytes = 1024",
		"box_rate_per_minute = 0",
		"box_max_messages = 0",
		"box_max_bytes = 0",
		`default_message_box = "a\tb"`,
		`default_message_box = "` + strings.Repeat("b", 129) + `"`,
	} {
		if _, err := Parse([]byte("[capbox]\n" + bad + "\n")); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func parseLabel(t *testing.T, literal string) *Config {
	t.Helper()
	cfg, err := Parse([]byte("[ops]\nalert_label = " + literal + "\n"))
	if err != nil {
		t.Fatalf("a bad label must never refuse a load: %v", err)
	}
	return cfg
}

func TestAlertLabelIsOffByDefaultAndKept(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil || cfg.Ops.AlertLabel != "" {
		t.Fatalf("default = %q, %v", cfg.Ops.AlertLabel, err)
	}
	for literal, want := range map[string]string{
		`"server-1"`: "server-1", `"  server 1  "`: "server 1", `"~ !"`: "~ !", `""`: "", `"   "`: "",
		`"` + strings.Repeat("a", 64) + `"`: strings.Repeat("a", 64),
	} {
		cfg := parseLabel(t, literal)
		if cfg.Ops.AlertLabel != want || len(cfg.Warnings) != 0 {
			t.Errorf("%s: label %q warnings %v, want %q and none", literal, cfg.Ops.AlertLabel, cfg.Warnings, want)
		}
	}
}

// At load a bad label is dropped with one fixed warning; the node still boots.
func TestAlertLabelBadValueIsIgnoredWithAWarningAtLoad(t *testing.T) {
	for name, literal := range map[string]string{
		"65 characters": `"` + strings.Repeat("a", 65) + `"`, "tab": `"a\tb"`, "newline": `"a\nb"`, "control": `"a\u0001b"`,
		"delete": `"a\u007fb"`, "non-ascii": `"serveur-é"`, "emoji": `"srv-🙂"`, "no-break space": `"a b"`,
		"leading tab": `"\tabc"`,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := parseLabel(t, literal)
			if cfg.Ops.AlertLabel != "" {
				t.Fatalf("label = %q, want it ignored", cfg.Ops.AlertLabel)
			}
			if len(cfg.Warnings) != 1 || cfg.Warnings[0] != AlertLabelIgnoredWarning {
				t.Fatalf("warnings = %v", cfg.Warnings)
			}
		})
	}
	if strings.Contains(AlertLabelIgnoredWarning, "label =") || strings.Contains(ErrAlertLabel.Error(), `"`) {
		t.Fatal("a fixed message must not carry a value")
	}
	// Through the real loader, with an overlay: the overlay is kept, the label dropped.
	dir := t.TempDir()
	path := filepath.Join(dir, "anvil.toml")
	if err := os.WriteFile(path, []byte("[node]\ndata_dir = '"+dir+"'\n[ops]\nalert_label = \"bad\\tlabel\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, settings.OverlayFileName), []byte("[node]\nname = 'overlay-name'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil || loaded.Ops.AlertLabel != "" || loaded.Node.Name != "overlay-name" {
		t.Fatalf("Load = %+v, %v", loaded, err)
	}
	found := false
	for _, warning := range loaded.Warnings {
		found = found || warning == AlertLabelIgnoredWarning
	}
	if !found {
		t.Fatalf("no warning at load: %v", loaded.Warnings)
	}
}

func TestAlertLabelWriteCheckRefusesOnlyAnIgnoredLabelItNames(t *testing.T) {
	bad := parseLabel(t, `"`+strings.Repeat("a", 65)+`"`)
	good := parseLabel(t, `"server-1"`)
	if err := AlertLabelWriteCheck([]string{"ops.alert_label"}, bad); !errors.Is(err, ErrAlertLabel) {
		t.Fatalf("bad label write = %v", err)
	}
	for name, tc := range map[string]struct {
		keys      []string
		effective any
	}{
		"good label": {[]string{"ops.alert_label"}, good},
		"unset":      {[]string{"ops.alert_label"}, parseLabel(t, `""`)},
		"other key":  {[]string{"node.name"}, bad},
		"not config": {[]string{"ops.alert_label"}, "x"},
	} {
		if err := AlertLabelWriteCheck(tc.keys, tc.effective); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

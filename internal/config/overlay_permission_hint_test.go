//go:build unix

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A plain account cannot read the settings overlay in an owner-only data
// directory. Load carries on with the base config, and the warning says why
// the overrides are missing and how to include them.
func TestLoadWarnsThatAnUnreadableOverlayNeedsSudo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a root test process can read a mode 000 directory")
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "node-a.toml")
	if err := os.WriteFile(path, []byte("[node]\nname = \"n\"\ndata_dir = \""+dataDir+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dataDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	var found string
	for _, warning := range cfg.Warnings {
		if strings.Contains(warning, "ignored unreadable") {
			found = warning
		}
	}
	if found == "" {
		t.Fatalf("no unreadable-overlay warning in %q", cfg.Warnings)
	}
	if !strings.Contains(found, "run with sudo") || strings.Contains(found, "\n") {
		t.Fatalf("warning must be one line and name sudo: %q", found)
	}
}

func TestLoadOverlayWarningHasNoSudoHintForOtherFailures(t *testing.T) {
	dataDir := t.TempDir()
	// An overlay that is a directory fails to read, but not for permission.
	if err := os.Mkdir(filepath.Join(dataDir, "settings.toml"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "node-a.toml")
	if err := os.WriteFile(path, []byte("[node]\nname = \"n\"\ndata_dir = \""+dataDir+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, warning := range cfg.Warnings {
		if strings.Contains(warning, "sudo") {
			t.Fatalf("a non-permission failure carried a sudo hint: %q", warning)
		}
	}
}

package settings_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestOverlayWriteTakesOnlyDataDirectoryLockWithRequiredModes(t *testing.T) {
	store, basePath, dir := newStore(t, "")
	if _, err := store.Set("content.serve", "off", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(basePath + ".lock"); !os.IsNotExist(err) {
		t.Fatalf("overlay write created base lock: %v", err)
	}
	for name, want := range map[string]os.FileMode{
		"settings.lock": 0660,
		"settings.toml": 0640,
	} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("%s mode = %o, want %o", name, got, want)
		}
	}
}

func TestBaseEditLocksBaseAndExistingDataDirectory(t *testing.T) {
	store, basePath, dir := newStore(t, "")
	if _, err := store.Set("content.serve", "off", settings.BaseLayer); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{basePath + ".lock", filepath.Join(dir, "settings.lock")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("required lock %s: %v", path, err)
		}
	}
}

func TestBaseEditSucceedsWithoutDataDirectory(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "not-created")
	basePath := filepath.Join(dir, "node.toml")
	base := fmt.Sprintf("[node]\ndata_dir = %q\n\n[content]\nserve = 'all'\n", missing)
	if err := os.WriteFile(basePath, []byte(base), 0644); err != nil {
		t.Fatal(err)
	}
	store := settings.NewStore(basePath, config.Config{}, func(data []byte) (any, error) {
		return config.Parse(data)
	})
	if _, err := store.Set("content.serve", "off", settings.BaseLayer); err != nil {
		t.Fatalf("offline base edit: %v", err)
	}
	if _, err := os.Stat(basePath + ".lock"); err != nil {
		t.Fatalf("base lock: %v", err)
	}
	if _, err := os.Stat(filepath.Join(missing, "settings.lock")); !os.IsNotExist(err) {
		t.Fatalf("missing data directory was touched: %v", err)
	}
}

func TestBaseDataDirectoryChangeIsRefused(t *testing.T) {
	store, _, _ := newStore(t, "")
	_, err := store.Set("node.data_dir", "/x", settings.BaseLayer)
	want := "node.data_dir is tied to the service unit; set it at install with `anvil deploy --set`"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}

func TestBaseDataDirectoryUnsetIsRefused(t *testing.T) {
	store, basePath, _ := newStore(t, "")
	wantBytes, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Unset("node.data_dir", settings.BaseLayer)
	want := "node.data_dir is tied to the service unit; set it at install with `anvil deploy --set`"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	gotBytes, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBytes) != string(wantBytes) {
		t.Fatalf("base config changed:\n%s", gotBytes)
	}
}

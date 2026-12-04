package settings_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

// A store's write check sees the keys each mutation touches and the
// configuration it would produce, on the overlay, the base and a patch; a
// refusal writes nothing.
func TestWriteCheckRunsOnEveryMutationAndRefusesBeforeWriting(t *testing.T) {
	store, basePath, dir := newStore(t, "")
	var gotKeys [][]string
	var lastCap int64
	refuse := false
	store.WithWriteCheck(func(keys []string, effective any) error {
		gotKeys = append(gotKeys, append([]string(nil), keys...))
		cfg, ok := effective.(*config.Config)
		if !ok {
			t.Fatalf("effective is %T", effective)
		}
		lastCap = cfg.Storage.MaxBytes
		if refuse {
			return errors.New("refused by the check")
		}
		return nil
	})

	if _, err := store.Set("storage.max_bytes", "1024", settings.OverlayLayer); err != nil || lastCap != 1024 {
		t.Fatalf("overlay set: %v, cap seen %d", err, lastCap)
	}
	if _, err := store.Unset("storage.max_bytes", settings.OverlayLayer); err != nil || lastCap != 0 {
		t.Fatalf("overlay unset: %v, cap seen %d", err, lastCap)
	}
	if _, err := store.Set("storage.max_bytes", "2048", settings.BaseLayer); err != nil || lastCap != 2048 {
		t.Fatalf("base set: %v, cap seen %d", err, lastCap)
	}
	enabled, err := settings.ParseAssignment(config.Config{}, "storage.enabled=false")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PatchChecked([]settings.Assignment{enabled}, []string{"content.serve"}, nil); err != nil {
		t.Fatalf("patch: %v", err)
	}
	want := [][]string{{"storage.max_bytes"}, {"storage.max_bytes"}, {"storage.max_bytes"}, {"storage.enabled", "content.serve"}}
	if !reflect.DeepEqual(gotKeys, want) {
		t.Fatalf("keys seen = %v, want %v", gotKeys, want)
	}

	baseBefore, _ := os.ReadFile(basePath)
	overlayBefore, _ := os.ReadFile(filepath.Join(dir, settings.OverlayFileName))
	refuse = true
	if _, err := store.Set("storage.max_bytes", "4096", settings.OverlayLayer); err == nil || !strings.Contains(err.Error(), "refused by the check") {
		t.Fatalf("refused overlay set: %v", err)
	}
	if _, err := store.Set("storage.max_bytes", "4096", settings.BaseLayer); err == nil {
		t.Fatal("refused base set was accepted")
	}
	if _, err := store.PatchChecked([]settings.Assignment{enabled}, nil, nil); err == nil {
		t.Fatal("refused patch was accepted")
	}
	baseAfter, _ := os.ReadFile(basePath)
	overlayAfter, _ := os.ReadFile(filepath.Join(dir, settings.OverlayFileName))
	if string(baseBefore) != string(baseAfter) || string(overlayBefore) != string(overlayAfter) {
		t.Fatalf("a refused write changed the files:\nbase %q -> %q\noverlay %q -> %q", baseBefore, baseAfter, overlayBefore, overlayAfter)
	}
	if entry, err := store.Get("storage.max_bytes"); err != nil || entry.Value != int64(2048) {
		t.Fatalf("effective cap after refusals = %#v (%v), want 2048", entry.Value, err)
	}
}

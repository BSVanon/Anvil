package sidecar

import (
	"bytes"
	"os"
	"testing"
)

func TestRegistryRevisionSurvivesRestartAndChangesOnOfflineEdit(t *testing.T) {
	dir := t.TempDir()
	first := New(dir, nil)
	if err := first.Add(DefaultEntry("x", "http://127.0.0.1:1")); err != nil {
		t.Fatal(err)
	}
	entry, _ := first.Get("x")
	restart := func() (*Registry, Entry) {
		t.Helper()
		r := New(dir, nil)
		if err := r.Load(); err != nil {
			t.Fatal(err)
		}
		loaded, ok := r.Get("x")
		if !ok {
			t.Fatal("registry lost entry")
		}
		return r, loaded
	}
	_, unchanged := restart()
	if unchanged.Revision() != entry.Revision() || entry.Revision() == "" {
		t.Fatal("unchanged entry lost its generation after restart")
	}
	raw, err := os.ReadFile(first.path)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte(`"description": ""`), []byte(`"description": "Offline edit"`), 1)
	if err := os.WriteFile(first.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	editedRegistry, edited := restart()
	if edited.Revision() == entry.Revision() || edited.Instance() != entry.Instance() {
		t.Fatal("offline edit should change the generation and keep the registration")
	}
	if err := editedRegistry.Set(entry); err != nil {
		t.Fatal(err)
	}
	_, reverted := restart()
	if reverted.Revision() == entry.Revision() || reverted.Revision() == edited.Revision() {
		t.Fatal("restoring the original configuration reused an older generation")
	}
	if err := editedRegistry.Remove(entry.Name); err != nil {
		t.Fatal(err)
	}
	if err := editedRegistry.Add(entry); err != nil {
		t.Fatal(err)
	}
	_, recreated := restart()
	if recreated.Instance() == entry.Instance() || recreated.Revision() == reverted.Revision() {
		t.Fatal("a recreated entry reused its previous registration or generation")
	}
}

//go:build unix

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/diagnostics"
	anvilversion "github.com/BSVanon/Anvil/internal/version"
)

// versionMatchBox is a box with no anvil unit (a fake systemctl that lists
// nothing), an installed binary that reports installed, and a node API that
// reports running on its /status. It returns that API's URL.
func versionMatchBox(t *testing.T, installed, running string) string {
	t.Helper()
	dir := t.TempDir()
	previousDir, previousBinary := cliSystemdDir, diagnostics.AnvilBinaryPath
	cliSystemdDir = dir
	t.Cleanup(func() { cliSystemdDir, diagnostics.AnvilBinaryPath = previousDir, previousBinary })
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	binary := filepath.Join(dir, "anvil")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho 'anvil v"+installed+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	diagnostics.AnvilBinaryPath = binary
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"` + running + `"}`))
	}))
	t.Cleanup(node.Close)
	return node.URL
}

// The text doctor compares the installed binary with the version the node's
// daemon reports, not with its own version: the doctor runs the installed
// binary, so that comparison could never differ.
func TestDoctorVersionMatchComparesTheNodesRunningDaemon(t *testing.T) {
	installed := anvilversion.Version // the doctor process is the installed binary
	t.Run("installed newer than running", func(t *testing.T) {
		apiURL := versionMatchBox(t, installed, "0.0.1")
		out := captureStdout(t, func() { runSelfHealingChecksWithAPI(t.TempDir(), apiURL, false, true, true) })
		if !strings.Contains(out, "running version v0.0.1 ≠ binary on disk v"+installed) || strings.Contains(out, "version match") {
			t.Fatalf("a daemon still on the old version was not reported:\n%s", out)
		}
	})
	t.Run("equal", func(t *testing.T) {
		apiURL := versionMatchBox(t, installed, installed)
		out := captureStdout(t, func() { runSelfHealingChecksWithAPI(t.TempDir(), apiURL, false, true, true) })
		if !strings.Contains(out, "✓ version match: running v"+installed+" = binary v"+installed) {
			t.Fatalf("matching versions not reported:\n%s", out)
		}
	})
	t.Run("daemon not answering", func(t *testing.T) {
		apiURL := versionMatchBox(t, installed, installed)
		out := captureStdout(t, func() { runSelfHealingChecksWithAPI(t.TempDir(), apiURL, false, true, false) })
		if strings.Contains(out, "✓ version match") || strings.Contains(out, "running version") ||
			!strings.Contains(out, "version match: the node's API did not report its version (skipped)") {
			t.Fatalf("an unanswering daemon was judged:\n%s", out)
		}
	})
}

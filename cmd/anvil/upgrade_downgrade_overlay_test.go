//go:build unix

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

// A downgrade to a release that reads the settings overlay strictly would lose
// every saved override when the overlay holds a key that release does not
// know, so the upgrade names the keys and how to remove them first.
func TestDowngradeWarnsOfOverlayKeysTheTargetDoesNotKnow(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%v err=%v", targets, err)
	}
	overlay := "[ops]\nalert_label = \"x\"\n\n[mesh]\nclosed = true\n"
	path := filepath.Join(targets[0].DataDir, settings.OverlayFileName)
	if err := os.WriteFile(path, []byte(overlay), 0o600); err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]bool{"v3.10.1": true, "v3.9.9": true, "v3.10.2": false, "v3.11.0": false} {
		var out bytes.Buffer
		warnDowngradeOverlay(&out, deps, target)
		text := out.String()
		if warned := strings.Contains(text, "ops.alert_label"); warned != want {
			t.Errorf("target %s: warned=%v, want %v\n%s", target, warned, want, text)
		}
		if strings.Contains(text, "does not know: mesh.closed") || strings.Contains(text, "unset -config "+targets[0].ConfigPath+" mesh.closed") {
			t.Errorf("target %s: a key the target knows was named:\n%s", target, text)
		}
		if want && !strings.Contains(text, "anvil config unset -config "+targets[0].ConfigPath+" ops.alert_label") {
			t.Errorf("target %s: the unset command is missing:\n%s", target, text)
		}
	}
}

// No overlay, or one of keys every release knows, prints nothing.
func TestDowngradeWarnsOfNothingWithoutNewKeys(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	var out bytes.Buffer
	warnDowngradeOverlay(&out, deps, "v3.10.1")
	if out.Len() != 0 {
		t.Fatalf("no overlay printed %q", out.String())
	}
}

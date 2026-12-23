package main

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

const (
	opsSurfaceKeyA = "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	opsSurfaceKeyB = "03bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// TestOpsPeerWatchSettingsUseEverySurface sets and refuses both ops keys through
// anvil config set, the installer's --set and PATCH /admin/settings.
func TestOpsPeerWatchSettingsUseEverySurface(t *testing.T) {
	rows := []struct {
		key, value string
		bad        []string
	}{
		{"ops.watch_peers", `["` + opsSurfaceKeyA + `", "` + opsSurfaceKeyB + `"]`,
			[]string{`["not-a-key"]`, `["` + opsSurfaceKeyA[:64] + `"]`, `["04` + opsSurfaceKeyA[2:] + `"]`}},
		{"ops.peer_silence_after", `"2m0s"`, []string{`"1m59s"`, `"24h1m0s"`, `"soon"`}},
		{"ops.peer_silence_after", `"24h0m0s"`, nil},
	}
	for _, surface := range []struct {
		name string
		set  func(*testing.T, string, string) error
	}{
		{"config set", setThroughConfigStore}, {"install", setThroughInstall}, {"admin patch", setThroughAdminPatch},
	} {
		t.Run(surface.name, func(t *testing.T) {
			for _, row := range rows {
				if err := surface.set(t, row.key, row.value); err != nil {
					t.Fatalf("set %s=%s: %v", row.key, row.value, err)
				}
				for _, bad := range row.bad {
					err := surface.set(t, row.key, bad)
					if err == nil || !strings.Contains(err.Error(), row.key) {
						t.Fatalf("%s=%s error = %v, want a refusal naming the key", row.key, bad, err)
					}
				}
			}
		})
	}
}

func TestOpsPeerWatchSettingsApplyAfterRestartAndUnset(t *testing.T) {
	for _, key := range []string{"ops.watch_peers", "ops.peer_silence_after"} {
		if got := settings.Applies(key); got != settings.AppliesRestart {
			t.Fatalf("%s applies %q, want restart", key, got)
		}
	}
	store, _ := operationalStore(t)
	for key, value := range map[string]string{"ops.watch_peers": `["` + opsSurfaceKeyA + `"]`, "ops.peer_silence_after": `"30m0s"`} {
		answer, err := store.SetAssignment(key+"="+value, settings.OverlayLayer)
		if err != nil || answer.Applies != settings.AppliesRestart {
			t.Fatalf("set %s: %+v %v", key, answer, err)
		}
		if _, err := store.Unset(key, settings.OverlayLayer); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
	}
	entry, err := store.Get("ops.peer_silence_after")
	if err != nil || entry.Value != "15m" || entry.Source != settings.SourceDefault {
		t.Fatalf("after unset the limit is %+v %v, want the 15m default", entry, err)
	}
	entry, err = store.Get("ops.watch_peers")
	if err != nil || entry.Source != settings.SourceDefault {
		t.Fatalf("after unset the watch list is %+v %v, want the default (off)", entry, err)
	}
}

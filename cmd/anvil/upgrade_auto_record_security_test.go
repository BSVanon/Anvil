package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAutomaticStateReaderRefusesLinksAndNeverCopiesFileMessages(t *testing.T) {
	const secret = "PRIVATE_STATE_SENTINEL"
	t.Run("symlink", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		victim := filepath.Join(deps.scope.Path, "state-source.json")
		state := autoUpdateState{Version: autoStateVersion, NeedsAttention: &autoNeedsAttention{Reason: secret, At: "2026-11-30T12:00:00Z"}}
		writePrivateAutoState(t, victim, state)
		if err := os.MkdirAll(filepath.Dir(deps.paths.statePath), 0755); err != nil {
			t.Fatal(err)
		}
		// The shared fixture seeds a state file; the link replaces it.
		if err := os.Remove(deps.paths.statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, deps.paths.statePath); err != nil {
			t.Fatal(err)
		}
		result := runAutomaticUpdate(0, deps)
		if result.Result != "needs_attention" || strings.Contains(result.Message, secret) {
			t.Fatalf("result=%+v", result)
		}
	})

	t.Run("root-readable message is normalized", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		state := autoUpdateState{Version: autoStateVersion, NeedsAttention: &autoNeedsAttention{Reason: secret, At: "2026-11-30T12:00:00Z"}}
		writePrivateAutoState(t, deps.paths.statePath, state)
		if err := os.Chmod(deps.paths.statePath, 0600); err != nil {
			t.Fatal(err)
		}
		result := runAutomaticUpdate(0, deps)
		stored, err := readAutoUpdateState(deps.paths.statePath, deps.scope)
		if err != nil || strings.Contains(result.Message, secret) || stored.NeedsAttention == nil ||
			stored.NeedsAttention.Reason != "installation_needs_attention" || stored.LastRun == nil || stored.LastRun.Message != "run_needs_attention" {
			t.Fatalf("result=%+v stored=%+v err=%v", result, stored, err)
		}
	})
}

func writePrivateAutoState(t *testing.T, path string, state autoUpdateState) {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestAutomaticStateRecordsFixedCodeInsteadOfResolverError(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	const secret = "PRIVATE_PROVIDER_SENTINEL"
	deps.resolve = func() (autoLatestRelease, error) { return autoLatestRelease{}, errors.New(secret) }
	result := runAutomaticUpdate(0, deps)
	stored, err := readAutoUpdateState(deps.paths.statePath, deps.scope)
	if err != nil || result.Result != "failed" || stored.LastRun == nil || stored.LastRun.Message != "run_failed" || strings.Contains(stored.LastRun.Message, secret) {
		t.Fatalf("result=%+v stored=%+v err=%v", result, stored, err)
	}
}

func TestUnreadableUnitInputContributesNoRecordMetadata(t *testing.T) {
	for _, target := range []string{"unreadable-unit", "unreadable-drop-in", "symlink-unit", "symlink-drop-in", "hardlink-unit", "hardlink-drop-in"} {
		t.Run(target, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			deps = rootedSystemdDeps(t, deps)
			deps.lookupUser = func(name string) (int, int, error) {
				if name != "anvil" {
					return 0, 0, errors.New("unexpected user")
				}
				return os.Geteuid() + 1, os.Getegid() + 1, nil
			}
			unit := strings.Contains(target, "unit")
			path := filepath.Join(deps.paths.systemdDir, "anvil-a.service")
			if !unit {
				path = writeDropIn(t, deps.scope.Path, "etc/systemd/system/anvil-a.service.d", "private.conf", "[Service]\n# private\n")
			}
			switch {
			case strings.HasPrefix(target, "unreadable-"):
				if err := os.Chmod(path, 0600); err != nil {
					t.Fatal(err)
				}
			default:
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				backing := filepath.Join(t.TempDir(), "backing")
				if err := os.WriteFile(backing, raw, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(target, "symlink-") {
					err = os.Symlink(backing, path)
				} else {
					err = os.Link(backing, path)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			deps.unitInfo = newFakeSystemd(deps.paths.systemdDir).unitInfo
			judgments, err := judgeNodeUnits(deps)
			if err != nil || len(judgments) != 1 || judgments[0].Reason == "" ||
				len(judgments[0].files) != 0 || len(judgments[0].dirs) != 0 {
				t.Fatalf("judgments=%+v err=%v", judgments, err)
			}
		})
	}
}

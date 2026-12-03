package main

import (
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestAutomaticReleaseDelayUsesLocalFirstSightHostedAndChain(t *testing.T) {
	for _, source := range []string{"hosted", "chain"} {
		t.Run(source, func(t *testing.T) {
			deps, release, now := automaticTestDeps(t)
			if err := os.Remove(deps.paths.statePath); err != nil {
				t.Fatal(err)
			}
			release.Source = source
			release.PublishedAt = formatAutoTime(time.Unix(1, 0))
			installed := 0
			deps.upgrade = func(_ releaseTarget, _ bool, before func() error, _ func(func() error) error, _ func(string)) (upgradeApplyResult, error) {
				installed++
				return upgradeApplyResult{}, before()
			}

			first := runAutomaticUpdate(24*time.Hour, deps)
			wantEligible := now.Add(24 * time.Hour)
			if first.Result != "waiting" || first.EligibleAt == nil || !first.EligibleAt.Equal(wantEligible) || installed != 0 {
				t.Fatalf("first outcome=%+v installed=%d want eligible=%s", first, installed, wantEligible)
			}

			restarted := deps
			*now = wantEligible
			if second := runAutomaticUpdate(24*time.Hour, restarted); second.Result != "installed" || installed != 1 {
				t.Fatalf("restart outcome=%+v installed=%d", second, installed)
			}
		})
	}
}

func TestAutomaticFirstSightHandlesFutureTimeZeroDelayAndCorruptEntry(t *testing.T) {
	t.Run("resolution completion is first sight", func(t *testing.T) {
		deps, release, now := automaticTestDeps(t)
		if err := os.Remove(deps.paths.statePath); err != nil {
			t.Fatal(err)
		}
		release.PublishedAt = formatAutoTime(time.Unix(1, 0))
		resolvedAt := now.Add(30 * time.Minute)
		deps.resolve = func() (autoLatestRelease, error) {
			*now = resolvedAt
			release.ServerDate = resolvedAt
			return *release, nil
		}

		got := runAutomaticUpdate(24*time.Hour, deps)
		wantEligible := resolvedAt.Add(24 * time.Hour)
		if got.Result != "waiting" || got.EligibleAt == nil || !got.EligibleAt.Equal(wantEligible) {
			t.Fatalf("outcome=%+v want eligible=%s", got, wantEligible)
		}
		firstSeen := readFirstSeenFixture(t, deps.paths.statePath)
		if firstSeen[release.Target.tag] != formatAutoTime(resolvedAt) {
			t.Fatalf("first_seen=%v want %s", firstSeen, formatAutoTime(resolvedAt))
		}
	})

	t.Run("future provider time is decision time", func(t *testing.T) {
		deps, release, now := automaticTestDeps(t)
		if err := os.Remove(deps.paths.statePath); err != nil {
			t.Fatal(err)
		}
		release.PublishedAt = formatAutoTime(now.Add(48 * time.Hour))
		got := runAutomaticUpdate(24*time.Hour, deps)
		if got.Result != "waiting" || got.EligibleAt == nil || !got.EligibleAt.Equal(now.Add(24*time.Hour)) {
			t.Fatalf("outcome=%+v", got)
		}
	})

	t.Run("zero delay remains immediate", func(t *testing.T) {
		deps, release, _ := automaticTestDeps(t)
		if err := os.Remove(deps.paths.statePath); err != nil {
			t.Fatal(err)
		}
		release.PublishedAt = formatAutoTime(time.Unix(1, 0))
		if got := runAutomaticUpdate(0, deps); got.Result != "installed" {
			t.Fatalf("outcome=%+v", got)
		}
	})

	t.Run("zero delay waits for future provider time", func(t *testing.T) {
		deps, release, now := automaticTestDeps(t)
		if err := os.Remove(deps.paths.statePath); err != nil {
			t.Fatal(err)
		}
		publishedAt := now.Add(2 * time.Hour)
		release.PublishedAt = formatAutoTime(publishedAt)
		got := runAutomaticUpdate(0, deps)
		if got.Result != "waiting" || got.EligibleAt == nil || !got.EligibleAt.Equal(publishedAt) {
			t.Fatalf("outcome=%+v want eligible=%s", got, publishedAt)
		}
	})

	t.Run("corrupt matching entry counts as now", func(t *testing.T) {
		deps, release, now := automaticTestDeps(t)
		release.PublishedAt = formatAutoTime(time.Unix(1, 0))
		writeFirstSeenFixture(t, deps, map[string]any{release.Target.tag: 42})
		got := runAutomaticUpdate(24*time.Hour, deps)
		if got.Result != "waiting" || got.EligibleAt == nil || !got.EligibleAt.Equal(now.Add(24*time.Hour)) {
			t.Fatalf("outcome=%+v", got)
		}
		firstSeen := readFirstSeenFixture(t, deps.paths.statePath)
		if firstSeen[release.Target.tag] != formatAutoTime(*now) {
			t.Fatalf("first_seen=%v", firstSeen)
		}
	})
}

func TestAutomaticFirstSightEvictsOldestSeventeenthTag(t *testing.T) {
	deps, release, now := automaticTestDeps(t)
	if err := os.Remove(deps.paths.statePath); err != nil {
		t.Fatal(err)
	}
	release.PublishedAt = formatAutoTime(time.Unix(1, 0))
	for patch := 1; patch <= 17; patch++ {
		release.Target.tag = "v3.8." + strconv.Itoa(patch)
		if got := runAutomaticUpdate(24*time.Hour, deps); got.Result != "waiting" {
			t.Fatalf("tag %s outcome=%+v", release.Target.tag, got)
		}
		*now = now.Add(time.Hour)
	}
	firstSeen := readFirstSeenFixture(t, deps.paths.statePath)
	if len(firstSeen) != 16 || firstSeen["v3.8.1"] != "" || firstSeen["v3.8.2"] == "" || firstSeen["v3.8.17"] == "" {
		t.Fatalf("first_seen=%v", firstSeen)
	}
}

func TestAutomaticFirstSightReadsV38StateAndKeepsOnlyNewerTags(t *testing.T) {
	t.Run("v3.8 state has an empty first-sight map", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		oldState := []byte(`{"version":1,"last_run":null,"last_installed":null,"skipped_releases":[],"needs_attention":null,"installing":null}`)
		if err := os.WriteFile(deps.paths.statePath, oldState, 0644); err != nil {
			t.Fatal(err)
		}
		state, err := readAutoUpdateState(deps.paths.statePath)
		if err != nil || state.Version != autoStateVersion || state.FirstSeen == nil || len(state.FirstSeen) != 0 {
			t.Fatalf("state=%+v err=%v", state, err)
		}
	})

	t.Run("old and running tags are pruned", func(t *testing.T) {
		deps, release, now := automaticTestDeps(t)
		at := formatAutoTime(now.Add(-time.Hour))
		state := autoUpdateState{FirstSeen: autoFirstSeen{"v3.6.9": at, "v3.7.0": at, "v3.8.0": at}}
		if err := writeAutoUpdateState(deps.paths.statePath, state, deps.scope); err != nil {
			t.Fatal(err)
		}
		release.Target.tag = "v3.7.0"
		if got := runAutomaticUpdate(24*time.Hour, deps); got.Result != "up_to_date" {
			t.Fatalf("outcome=%+v", got)
		}
		firstSeen := readFirstSeenFixture(t, deps.paths.statePath)
		if len(firstSeen) != 1 || firstSeen["v3.8.0"] == "" {
			t.Fatalf("first_seen=%v", firstSeen)
		}
	})
}

func writeFirstSeenFixture(t *testing.T, deps autoUpdateDeps, firstSeen map[string]any) {
	t.Helper()
	if err := writeAutoUpdateState(deps.paths.statePath, autoUpdateState{}, deps.scope); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(deps.paths.statePath)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	state["first_seen"] = firstSeen
	raw, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deps.paths.statePath, raw, 0644); err != nil {
		t.Fatal(err)
	}
}

func readFirstSeenFixture(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		FirstSeen map[string]string `json:"first_seen"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	return state.FirstSeen
}

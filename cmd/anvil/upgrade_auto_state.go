package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/BSVanon/Anvil/internal/fsutil"
)

const autoStateVersion = 1

type autoLastRun struct {
	At         string  `json:"at"`
	Result     string  `json:"result"`
	Release    string  `json:"release"`
	EligibleAt *string `json:"eligible_at"`
	Message    string  `json:"message"`
}

type autoLastInstalled struct {
	Release string `json:"release"`
	At      string `json:"at"`
}

type autoSkippedRelease struct {
	Release string `json:"release"`
	Reason  string `json:"reason"`
	At      string `json:"at"`
}

type autoNeedsAttention struct {
	Reason string `json:"reason"`
	At     string `json:"at"`
}

type autoInstalling struct {
	Release   string `json:"release"`
	From      string `json:"from"`
	StartedAt string `json:"started_at"`
}

type autoFailureState struct {
	Release   string `json:"release"`
	Count     int    `json:"count"`
	NextTryAt string `json:"next_try_at"`
}

type autoUpdateState struct {
	Version         int                  `json:"version"`
	LastRun         *autoLastRun         `json:"last_run"`
	LastInstalled   *autoLastInstalled   `json:"last_installed"`
	SkippedReleases []autoSkippedRelease `json:"skipped_releases"`
	NeedsAttention  *autoNeedsAttention  `json:"needs_attention"`
	Installing      *autoInstalling      `json:"installing"`
	Failure         *autoFailureState    `json:"failure,omitempty"`
}

type autoStatus struct {
	Enabled         *bool                `json:"enabled"`
	DelaySeconds    int64                `json:"delay_seconds"`
	CurrentVersion  string               `json:"current_version"`
	NextRun         *string              `json:"next_run"`
	LastRun         *autoLastRun         `json:"last_run"`
	LastInstalled   *autoLastInstalled   `json:"last_installed"`
	SkippedReleases []autoSkippedRelease `json:"skipped_releases"`
	NeedsAttention  *autoNeedsAttention  `json:"needs_attention"`
	Installing      *autoInstalling      `json:"installing"`
	StateError      *string              `json:"state_error"`
	TimerError      *string              `json:"timer_error"`
}

func readAutoUpdateState(path string) (autoUpdateState, error) {
	state := autoUpdateState{Version: autoStateVersion, SkippedReleases: []autoSkippedRelease{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, fmt.Errorf("read automatic-update state %s: %w", path, err)
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return autoUpdateState{}, fmt.Errorf("parse automatic-update state %s: %w", path, err)
	}
	if state.SkippedReleases == nil {
		state.SkippedReleases = []autoSkippedRelease{}
	}
	state.Version = autoStateVersion
	return state, nil
}

func writeAutoUpdateState(path string, state autoUpdateState, owner func(string) error) error {
	if err := writeAutoUpdateStateFile(path, state, owner); err != nil {
		return fmt.Errorf("write automatic-update state %s: %w", path, err)
	}
	return nil
}

func writeAutoUpdateStateFile(path string, state autoUpdateState, owner func(string) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		return err
	}
	if owner != nil {
		if err := owner(dir); err != nil {
			return fmt.Errorf("set state directory owner: %w", err)
		}
	}
	state.Version = autoStateVersion
	if len(state.SkippedReleases) > 20 {
		state.SkippedReleases = state.SkippedReleases[len(state.SkippedReleases)-20:]
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	remove := true
	defer func() {
		_ = tmp.Close()
		if remove {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0644); err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if owner != nil {
		if err := owner(tmpPath); err != nil {
			return fmt.Errorf("set state file owner: %w", err)
		}
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	remove = false
	if err := fsutil.SyncDir(dir); err != nil {
		if pathErr, ok := err.(*os.PathError); ok && pathErr.Op == "open" {
			return fmt.Errorf("open state directory for sync: %w", err)
		}
		return fmt.Errorf("sync state directory: %w", err)
	}
	return nil
}

func rememberSkipped(state *autoUpdateState, release, reason string, now time.Time) {
	for i := range state.SkippedReleases {
		if state.SkippedReleases[i].Release == release {
			return
		}
	}
	state.SkippedReleases = append(state.SkippedReleases, autoSkippedRelease{
		Release: release, Reason: reason, At: formatAutoTime(now),
	})
	if len(state.SkippedReleases) > 20 {
		state.SkippedReleases = state.SkippedReleases[len(state.SkippedReleases)-20:]
	}
}

func isSkipped(state autoUpdateState, release string) (autoSkippedRelease, bool) {
	for _, skipped := range state.SkippedReleases {
		if skipped.Release == release {
			return skipped, true
		}
	}
	return autoSkippedRelease{}, false
}

func newestSkippedFirst(skipped []autoSkippedRelease) []autoSkippedRelease {
	out := make([]autoSkippedRelease, len(skipped))
	copy(out, skipped)
	sort.SliceStable(out, func(i, j int) bool { return out[i].At > out[j].At })
	return out
}

func formatAutoTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

const (
	autoStateVersion     = 2
	maxAutoFirstSeenTags = 16
	maxAutoStateSize     = 64 << 10
)

type autoLastRun struct {
	At                    string  `json:"at"`
	Result                string  `json:"result"`
	Release               string  `json:"release"`
	EligibleAt            *string `json:"eligible_at"`
	Message               string  `json:"message"`
	DiscoveryConfigStatus string  `json:"discovery_config_status,omitempty"`
	DiscoveryIncomplete   bool    `json:"discovery_incomplete,omitempty"`
	DiscoveryBound        string  `json:"discovery_bound,omitempty"`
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

type autoFirstSeen map[string]string

func (seen *autoFirstSeen) UnmarshalJSON(raw []byte) error {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		*seen = autoFirstSeen{}
		return nil
	}
	result := make(autoFirstSeen, len(values))
	for tag, value := range values {
		var at string
		if json.Unmarshal(value, &at) == nil {
			result[tag] = at
		}
	}
	*seen = result
	return nil
}

type autoUpdateState struct {
	Version         int                  `json:"version"`
	LastRun         *autoLastRun         `json:"last_run"`
	LastInstalled   *autoLastInstalled   `json:"last_installed"`
	SkippedReleases []autoSkippedRelease `json:"skipped_releases"`
	NeedsAttention  *autoNeedsAttention  `json:"needs_attention"`
	Installing      *autoInstalling      `json:"installing"`
	Failure         *autoFailureState    `json:"failure,omitempty"`
	FirstSeen       autoFirstSeen        `json:"first_seen"`
}

func readAutoUpdateState(path string, scopes ...updatepolicy.RootScope) (autoUpdateState, error) {
	state := autoUpdateState{Version: autoStateVersion, SkippedReleases: []autoSkippedRelease{}, FirstSeen: autoFirstSeen{}}
	scope := updatepolicy.RootScope{Path: filepath.Dir(path), UID: os.Geteuid()}
	if len(scopes) == 1 {
		scope = scopes[0]
	}
	raw, err := scope.ReadRootFile(path, maxAutoStateSize)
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
	state.FirstSeen = boundAutoFirstSeen(state.FirstSeen)
	normalizeAutoStateMessages(&state)
	state.Version = autoStateVersion
	return state, nil
}

func writeAutoUpdateState(path string, state autoUpdateState, scope updatepolicy.RootScope) error {
	if err := writeAutoUpdateStateFile(path, state, scope); err != nil {
		return fmt.Errorf("write automatic-update state %s: %w", path, err)
	}
	return nil
}

func writeAutoUpdateStateFile(path string, state autoUpdateState, scope updatepolicy.RootScope) error {
	normalizeAutoStateMessages(&state)
	state.Version = autoStateVersion
	if len(state.SkippedReleases) > 20 {
		state.SkippedReleases = state.SkippedReleases[len(state.SkippedReleases)-20:]
	}
	state.FirstSeen = boundAutoFirstSeen(state.FirstSeen)
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return scope.WriteRootFile(path, raw, 0644)
}

func normalizeAutoStateMessages(state *autoUpdateState) {
	if state.LastRun != nil {
		state.LastRun.Message = storedAutoResultCode(state.LastRun.Result)
	}
	for index := range state.SkippedReleases {
		state.SkippedReleases[index].Reason = "release_skipped"
	}
	if state.NeedsAttention != nil {
		state.NeedsAttention.Reason = "installation_needs_attention"
	}
}

func storedAutoResultCode(result string) string {
	switch result {
	case "needs_attention", "busy", "failed", "backing_off", "held_major", "up_to_date", "waiting", "skipped", "disabled", "installed", "installed_with_warnings":
		return "run_" + result
	default:
		return "run_unknown"
	}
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

type autoFirstSeenEntry struct {
	tag  string
	at   string
	time time.Time
}

func boundAutoFirstSeen(seen autoFirstSeen) autoFirstSeen {
	entries := make([]autoFirstSeenEntry, 0, len(seen))
	for tag, at := range seen {
		when, err := time.Parse(time.RFC3339, at)
		if err != nil || anvilrelease.ValidTag(tag) != nil {
			continue
		}
		entries = append(entries, autoFirstSeenEntry{tag: tag, at: formatAutoTime(when), time: when})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].time.Equal(entries[j].time) {
			return entries[i].tag < entries[j].tag
		}
		return entries[i].time.Before(entries[j].time)
	})
	if len(entries) > maxAutoFirstSeenTags {
		entries = entries[len(entries)-maxAutoFirstSeenTags:]
	}
	result := make(autoFirstSeen, len(entries))
	for _, entry := range entries {
		result[entry.tag] = entry.at
	}
	return result
}

func pruneAutoFirstSeen(state *autoUpdateState, current string, now time.Time) {
	seen := boundAutoFirstSeen(state.FirstSeen)
	for tag, at := range seen {
		when, _ := time.Parse(time.RFC3339, at)
		comparison, err := semverCompare(tag, current)
		if err != nil || comparison <= 0 || when.After(now) {
			delete(seen, tag)
		}
	}
	state.FirstSeen = seen
}

func firstSeenForRelease(state *autoUpdateState, current, tag string, now time.Time) time.Time {
	now = now.UTC()
	pruneAutoFirstSeen(state, current, now)
	if at, ok := state.FirstSeen[tag]; ok {
		when, _ := time.Parse(time.RFC3339, at)
		return when
	}
	state.FirstSeen[tag] = formatAutoTime(now)
	state.FirstSeen = boundAutoFirstSeen(state.FirstSeen)
	return now
}

func formatAutoTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

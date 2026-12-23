package publication

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

const JournalFileName = "nodepost.json"

// PendingOlderThan counts journal entries that still need tracker delivery.
// This read-only projection is used during configuration loading, before the
// node poster and its strict journal reader are available.
func PendingOlderThan(dataDir string, age time.Duration, now time.Time) (int, error) {
	f, err := os.Open(filepath.Join(dataDir, JournalFileName))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var state struct {
		Version int `json:"version"`
		Entries []struct {
			Kind      string    `json:"kind"`
			Stage     string    `json:"stage"`
			FirstSeen time.Time `json:"first_seen"`
			Trackers  []struct {
				Delivered bool `json:"delivered"`
			} `json:"trackers"`
		} `json:"entries"`
	}
	decoder := json.NewDecoder(io.LimitReader(f, MaxLegacyBytes+(17<<20)+1))
	if err := decoder.Decode(&state); err != nil {
		return 0, err
	}
	if state.Version != 2 {
		return 0, errors.New("unsupported node advert journal version")
	}
	cutoff := now.UTC().Add(-age)
	count := 0
	for _, entry := range state.Entries {
		// A withdrawal is delivered only after it settles; until then it is
		// posting work, reported by the posting alarm.
		withdrawal := entry.Kind == "automatic_withdrawal" || entry.Kind == "manual_withdrawal"
		if entry.FirstSeen.IsZero() || entry.FirstSeen.After(cutoff) || withdrawal && entry.Stage != "settled" {
			continue
		}
		for _, tracker := range entry.Trackers {
			if !tracker.Delivered {
				count++
				break
			}
		}
	}
	return count, nil
}

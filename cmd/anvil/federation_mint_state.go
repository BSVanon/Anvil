package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// mintStateFile is the gate's persisted state, in the data dir next to the
// good-neighbour state.
const mintStateFile = "advert_mint_gate.json"

// mintState is what the gate keeps across restarts: the last mint, and the
// failure streak that sets the next allowed mint time.
type mintState struct {
	LastTxID    string    `json:"last_txid,omitempty"`
	LastAt      time.Time `json:"last_at,omitzero"`
	Resolved    bool      `json:"resolved,omitempty"` // the wallet reported the last mint completed or failed
	Counted     bool      `json:"counted,omitempty"`  // the last mint's failure is already in the streak
	Streak      int       `json:"streak,omitempty"`
	NextAllowed time.Time `json:"next_allowed,omitzero"`
}

// loadMintState reads the state file. A missing file is a fresh state; a
// corrupt one is a fresh state with one Warn.
func loadMintState(path string, logger *slog.Logger) mintState {
	if path == "" {
		return mintState{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && logger != nil {
			logger.Warn("advertisement mint gate state unreadable; starting fresh")
		}
		return mintState{}
	}
	var st mintState
	if err := json.Unmarshal(data, &st); err != nil || st.Streak < 0 {
		if logger != nil {
			logger.Warn("advertisement mint gate state corrupt; starting fresh")
		}
		return mintState{}
	}
	return st
}

// saveMintState writes the state atomically: temp file, fsync, rename.
func saveMintState(path string, st mintState) error {
	if path == "" {
		return nil
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), mintStateFile+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(name)
		return fmt.Errorf("write advertisement mint gate state: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

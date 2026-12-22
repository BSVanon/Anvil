package sidecar

import (
	"errors"
	"os"
	"path/filepath"
)

// StateCode reports a fixed reason for an unavailable authoritative snapshot.
func (r *Registry) StateCode() string {
	switch r.stateStatus() {
	case StateUnreadable:
		return StateUnreadable
	case StateDamaged:
		return StateDamaged
	case StateMissing:
		return StateMissing
	case StateMigration:
		return StateMigration
	case StateLock:
		return StateLock
	default:
		return ""
	}
}

func (r *Registry) stateStatus() string {
	if r == nil {
		return ""
	}
	path := statePath(r.path)
	_, stamp, err := readState(path)
	if err != nil {
		return stateCode(err)
	}
	if stamp == (fileStamp{}) && (r.loadedState.Load() || stateWasSaved(path)) {
		return StateMissing
	}
	if fault := r.stateFault.Load(); fault != nil {
		return *fault
	}
	return ""
}

// OfflineStateCode checks the authoritative file without repairing or migrating it.
func OfflineStateCode(dataDir string) string {
	path := filepath.Join(dataDir, stateFileName)
	_, stamp, err := readState(path)
	if err != nil {
		return stateCode(err)
	}
	if stamp == (fileStamp{}) && stateWasSaved(path) {
		return StateMissing
	}
	return ""
}

// HasStateFootprint reports whether the data dir has ever held side-car state:
// the state file, its marker, or the v3.10.1 registry it migrates from. A stat
// error other than "does not exist" counts as present, so callers fail safe.
func HasStateFootprint(dataDir string) bool {
	path := filepath.Join(dataDir, stateFileName)
	for _, candidate := range []string{path, path + ".present", filepath.Join(dataDir, legacyRegistryName)} {
		if _, err := os.Lstat(candidate); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

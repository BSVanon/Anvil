package sidecar

import "path/filepath"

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

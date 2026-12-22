package sidecar

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/fsutil"
)

func (r *Registry) load(ctx context.Context, force bool) error {
	if err := r.lockDisk(ctx); err != nil {
		return err
	}
	defer func() { <-r.disk }()
	// Empty nodes can start without waiting for an unused registry lock.
	if !r.loadedState.Load() && r.stateFault.Load() == nil {
		path := statePath(r.path)
		dir := filepath.Dir(path)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) &&
			!stateWasSaved(path) && !legacyPresent(dir) {
			return nil
		}
	}
	var entered bool
	load := func(check func() error) error {
		entered = true
		return r.loadState(check, force)
	}
	err := withCheckedSidecarLock(ctx, r.path, false, load)
	if errors.Is(err, errLockRequired) {
		entered = false
		err = withCheckedSidecarLock(ctx, r.path, true, load)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		if !entered {
			err = stateError(StateLock)
		}
		r.rejectState(err)
	}
	return err
}

func (r *Registry) loadState(check func() error, force bool) error {
	path := statePath(r.path)
	state, stamp, err := readState(path)
	if stamp != (fileStamp{}) {
		r.loadedState.Store(true)
	}
	if err != nil {
		return err
	}
	if stamp == (fileStamp{}) {
		dir := filepath.Dir(r.path)
		if r.loadedState.Load() || stateWasSaved(path) {
			return stateError(StateMissing)
		}
		if !legacyPresent(dir) {
			if r.stateFault.Load() != nil {
				r.replace(nil)
				r.stateFault.Store(nil)
			}
			return nil
		}
		if check == nil {
			return errLockRequired
		}
		state, stamp, err = r.migrateState(check)
		if err != nil {
			return err
		}
	}
	if !force && !r.pending && stamp != (fileStamp{}) && stamp == r.stamp && r.stateFault.Load() == nil {
		return nil
	}
	if err := r.validateBindings(state.Entries); err != nil {
		return err
	}
	if err := ensureStateMarker(path, check); err != nil {
		return err
	}
	if state.Backup != "" || r.pending {
		if check == nil {
			return errLockRequired
		}
		if r.pending && fsutil.SyncDir(filepath.Dir(r.path)) != nil {
			return stateError(StateUnreadable)
		}
		if err := archiveLegacy(filepath.Dir(r.path), state.Backup, check); err != nil {
			return err
		}
	}
	r.pending = false
	r.publishState(state, stamp)
	return nil
}

func (r *Registry) migrateState(check func() error) (stateFile, fileStamp, error) {
	state, err := r.migrationSnapshot()
	if err != nil {
		return stateFile{}, fileStamp{}, err
	}
	data, err := state.encode()
	if err != nil || prepareLegacyArchive(filepath.Dir(r.path), state.Backup) != nil {
		return stateFile{}, fileStamp{}, stateError(StateMigration)
	}
	path := statePath(r.path)
	staged, err := r.writeRegistry(data, checkStateVersion(path, fileStamp{}, check))
	if err != nil {
		return stateFile{}, fileStamp{}, stateError(StateMigration)
	}
	stamp, err := committedStateStamp(path, staged, data)
	if err != nil && stateCode(err) == "" {
		err = stateError(StateMigration)
	}
	return state, stamp, err
}

// stateForWrite is called only with the checked lock held. An installation
// can seed legacy files before the daemon or a local credential command runs.
func (r *Registry) stateForWrite(check func() error) (stateFile, fileStamp, error) {
	path := statePath(r.path)
	state, stamp, err := readState(path)
	if stamp != (fileStamp{}) {
		r.loadedState.Store(true)
	}
	if err != nil {
		if stateCode(err) != "" {
			return stateFile{}, stamp, stateError(stateCode(err))
		}
		return stateFile{}, stamp, err
	}
	dir := filepath.Dir(r.path)
	if stamp != (fileStamp{}) {
		if r.validateBindings(state.Entries) != nil {
			return stateFile{}, stamp, stateError(StateDamaged)
		}
		if err := ensureStateMarker(path, check); err != nil {
			return stateFile{}, stamp, err
		}
		return state, stamp, archiveLegacy(dir, state.Backup, check)
	}
	switch {
	case r.loadedState.Load() || stateWasSaved(path):
		return stateFile{}, stamp, stateError(StateMissing)
	case legacyPresent(dir):
		state, err = r.migrationSnapshot()
		var bindingErr *BindingError
		if errors.As(err, &bindingErr) {
			err = stateError(StateMigration)
		}
	default:
		state.Keys = make(map[string]credential)
	}
	return state, stamp, err
}

// Record valid snapshots saved by an earlier build or restored from backup.
func ensureStateMarker(path string, check func() error) error {
	if stateMarkerExists(path) {
		return nil
	}
	if check == nil {
		return errLockRequired
	}
	if check() != nil || markStateSaved(path) != nil || fsutil.SyncDir(filepath.Dir(path)) != nil {
		return stateError(StateUnreadable)
	}
	return nil
}

func (r *Registry) publishState(state stateFile, stamp fileStamp) {
	r.loadedState.Store(true)
	r.stamp = stamp
	r.replaceServices(state.Entries, "", false, state.Keys, true)
	r.stateFault.Store(nil)
}

func (r *Registry) rejectState(err error) {
	code := stateCode(err)
	if code == "" {
		code = StateMigration
	}
	old := r.stateFault.Swap(&code)
	if old == nil || *old != code {
		r.logger.Warn("sidecar state unavailable", "code", code)
	}
	if r.HasDecisionBindings() || r.pending {
		r.pauseUnconfirmed()
	} else {
		r.replaceServices(nil, blockAllRegistrations, false, nil, true)
	}
	// When the authoritative state is unreadable, a fresh process cannot
	// tell which hosted declarations were bound. Pause them until recovery.
	var hosted [bindingKinds][]string
	for kind, names := range [bindingKinds]map[string]bool{r.catalog.LookupServices, r.catalog.AdmissionTopics} {
		for name, active := range names {
			if active {
				hosted[kind] = append(hosted[kind], name)
			}
		}
	}
	r.retainDecisionBindings(&hosted)
}

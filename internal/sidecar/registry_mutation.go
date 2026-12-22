package sidecar

import (
	"context"
	"errors"
	"path/filepath"
	"slices"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

var (
	ErrRegistryConflict = errors.New("sidecar registry changed during write")
	ErrRepairPending    = errors.New("sidecar registry committed; repair pending")
)

const blockAllRegistrations = "*"

func (r *Registry) mutate(name string, add, saving bool, change func([]Entry, int) ([]Entry, error)) error {
	ctx := context.Background()
	if err := r.lockDisk(ctx); err != nil {
		return err
	}
	defer func() { <-r.disk }()
	return withCheckedSidecarLock(ctx, r.path, true, func(check func() error) error {
		state, stamp, err := r.stateForWrite(check)
		if err != nil {
			r.rejectState(err)
			return err
		}
		index := slices.IndexFunc(state.Entries, func(e Entry) bool { return e.Name == name })
		state.Entries, err = change(state.Entries, index)
		if err != nil {
			return err
		}
		if err := r.validateBindings(state.Entries); err != nil {
			return err
		}
		switch {
		case add:
			key, err := randomHex(32)
			if err != nil {
				return errSecrets
			}
			state.Keys[name] = credential{Key: key, Instance: state.Entries[len(state.Entries)-1].instance}
		case !saving:
			delete(state.Keys, name)
		}
		if _, err := encodeEntries(state.Entries); err != nil {
			return err
		}
		data, err := state.encode()
		if err != nil {
			return err
		}
		return r.commitState(name, state, stamp, data, check)
	})
}

func (r *Registry) commitState(name string, state stateFile, original fileStamp, data []byte, check func() error) error {
	path := statePath(r.path)
	if original == (fileStamp{}) {
		if err := prepareLegacyArchive(filepath.Dir(path), state.Backup); err != nil {
			return err
		}
	}
	staged, writeErr := r.writeRegistry(data, checkStateVersion(path, original, check))
	if errors.Is(writeErr, ErrRegistryConflict) {
		if err := r.loadState(check, true); err != nil {
			r.rejectState(err)
		}
		return ErrRegistryConflict
	}
	if writeErr != nil && !errors.Is(writeErr, sitesfile.ErrAtomicWriteDirSync) {
		return errSidecarFile
	}
	r.loadedState.Store(true)
	stamp, err := committedStateStamp(path, staged, data)
	if errors.Is(err, ErrRegistryConflict) {
		if err := r.loadState(check, true); err != nil {
			r.rejectState(err)
		}
		return ErrRegistryConflict
	}
	if err != nil || writeErr != nil {
		r.pending = true
		r.replaceServices(state.Entries, name, true, state.Keys, true)
		if err != nil {
			r.rejectState(err)
		}
		return ErrRepairPending
	}
	r.pending = false
	r.publishState(state, stamp)
	if original == (fileStamp{}) && archiveLegacy(filepath.Dir(r.path), state.Backup, check) != nil {
		r.pending = true
		return ErrRepairPending
	}
	return nil
}

func (r *Registry) revisionCurrent(entry Entry) bool {
	_, ok := r.secretForRevision(entry)
	return ok
}

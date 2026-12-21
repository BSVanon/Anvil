package sidecar

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"syscall"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

var (
	ErrRegistryConflict = errors.New("sidecar registry changed during write")
	ErrRepairPending    = errors.New("sidecar registry committed; repair pending")
)

// An unreadable intent could refer to any registration.
const blockAllRegistrations = "*"

// The registry rename is the commit point. An Add intent ties the new key to
// its instance. Add and Set intents retain the admission policy until a
// registry read and a durable binding snapshot resolve the write.
type keyIntent struct {
	Name, Instance, Secret string
	Edit                   string `json:",omitempty"`
	Bindings               *[bindingKinds][]string
	PreviousBindings       *[bindingKinds][]string `json:",omitempty"`
}

func keyIntentPath(path string) string { return path + ".pending-key" }

func readKeyIntent(path string) (keyIntent, error) {
	var intent keyIntent
	record := struct {
		*keyIntent
		Bindings, PreviousBindings json.RawMessage
	}{keyIntent: &intent}
	stamp, err := readJSON(keyIntentPath(path), &record, true)
	if err != nil {
		return keyIntent{}, errSecrets
	}
	if stamp == (fileStamp{}) {
		return intent, nil
	}
	if record.Bindings == nil || !ValidName(intent.Name) || !validHexToken(intent.Instance, 16) {
		return keyIntent{}, errSecrets
	}
	if intent.Edit == "" && !validHexToken(intent.Secret, 32) ||
		intent.Edit != "" && (!validHexToken(intent.Edit, 16) || intent.Secret != "") {
		return keyIntent{}, errSecrets
	}
	intent.Bindings, err = decodeIntentBindings(record.Bindings)
	if err != nil {
		return keyIntent{}, err
	}
	if record.PreviousBindings != nil {
		intent.PreviousBindings, err = decodeIntentBindings(record.PreviousBindings)
		if err != nil {
			return keyIntent{}, errSecrets
		}
	}
	return intent, nil
}

func decodeIntentBindings(data json.RawMessage) (*[bindingKinds][]string, error) {
	var slots [][]string
	if json.Unmarshal(data, &slots) != nil || len(slots) != int(bindingKinds) {
		return nil, errSecrets
	}
	names := [bindingKinds][]string(slots)
	if entryWithBindings(names).validateBindingNames() != nil {
		return nil, errSecrets
	}
	return &names, nil
}

func (r *Registry) guardMissingSnapshot(stamp fileStamp) error {
	if stamp != (fileStamp{}) {
		return nil
	}
	if err := r.restoreDecisionBindings(); err != nil {
		return err
	}
	if r.HasDecisionBindings() || r.pending && r.warning == registryWarning {
		return errRegistry
	}
	if _, err := os.Lstat(keyIntentPath(r.path)); !errors.Is(err, os.ErrNotExist) {
		return errRegistry
	}
	return nil
}

func (r *Registry) reconcileMutation(ctx context.Context, entries []Entry, locked bool) (blocked string, resolvedIntent bool, err error) {
	intent, err := readKeyIntent(r.path)
	if err != nil {
		return blockAllRegistrations, false, err
	}
	retired, err := r.secrets.readRetirements()
	if err != nil {
		return blockAllRegistrations, false, err
	}
	if !locked && (intent.Name != "" || len(retired) != 0) {
		return "", false, errLockRequired
	}
	activeAdd := intent.Secret != "" && slices.ContainsFunc(entries, func(entry Entry) bool {
		return entry.Name == intent.Name && entry.instance == intent.Instance
	})
	prepared := keyIntent{}
	if activeAdd {
		prepared = intent
	}
	err = r.secrets.reconcile(ctx, entries, locked, prepared, retired)
	if err != nil {
		if activeAdd && len(retired) == 0 {
			return intent.Name, false, err
		}
		return "", false, err
	}
	return "", intent.Name != "", nil
}

func (r *Registry) mutate(name string, add, saving bool, change func([]Entry, int) ([]Entry, error)) error {
	ctx := context.Background()
	r.disk <- struct{}{}
	defer func() { <-r.disk }()
	return withSidecarLock(ctx, r.path, true, func(bool) error {
		entries, original, err := r.read()
		if err != nil {
			_ = r.rejectDecisionReload(original, err)
			return errRegistry
		}
		if err := r.guardMissingSnapshot(original); err != nil {
			return r.rejectDecisionReload(original, err)
		}
		index := slices.IndexFunc(entries, func(e Entry) bool { return e.Name == name })
		var previous [bindingKinds][]string
		if saving && !add && index >= 0 {
			previous = entries[index].bindingNames()
		}
		entries, err = change(entries, index)
		if err != nil {
			return err
		}
		if err := r.validateBindings(entries); err != nil {
			return err
		}
		data, err := encodeEntries(entries)
		if err != nil {
			return err
		}
		if intent, err := readKeyIntent(r.path); err != nil || intent.Name != "" {
			return errSecrets
		}
		if !saving {
			return r.commitMutation(ctx, original, data, nil, name)
		}
		if _, err := r.secrets.read(); err != nil {
			return err
		}
		if add {
			index = len(entries) - 1
		}
		intent := keyIntent{Name: name, Instance: entries[index].instance, Edit: entries[index].edit}
		if !validHexToken(intent.Instance, 16) {
			return errRegistry
		}
		if add {
			intent.Secret, err = randomHex(32)
			if err != nil {
				return errSecrets
			}
		}
		names := decisionBindingNames(entries)
		intent.Bindings = &names
		if hasBindingNames(previous) {
			intent.PreviousBindings = &previous
		}
		if err := writeJSON(keyIntentPath(r.path), intent); err != nil {
			return errSecrets
		}
		return r.commitMutation(ctx, original, data, &intent, "")
	})
}

func (r *Registry) commitMutation(ctx context.Context, original fileStamp, data []byte, intent *keyIntent, removing string) error {
	writeErr := r.writeRegistry(data, func() error {
		_, current, err := r.read()
		if err != nil {
			return errSidecarFile
		}
		if current != original {
			if current == (fileStamp{}) {
				return errSidecarFile
			}
			return ErrRegistryConflict
		}
		if removing != "" {
			return r.secrets.recordRetirement(removing)
		}
		return nil
	})
	return r.finishMutation(ctx, original, sha256.Sum256(data), intent, writeErr)
}

func (r *Registry) finishMutation(ctx context.Context, original fileStamp, intended [sha256.Size]byte, intent *keyIntent, writeErr error) error {
	loaded, stamp, err := r.read()
	renamed := writeErr == nil || errors.Is(writeErr, sitesfile.ErrAtomicWriteDirSync)
	replaced := stamp.digest == intended
	confirmedConflict := errors.Is(writeErr, ErrRegistryConflict) || !replaced && err == nil && stamp != (fileStamp{})
	if err == nil && !renamed && !replaced && !errors.Is(writeErr, ErrRegistryConflict) && stamp == original {
		if intent != nil {
			r.pending = os.Remove(keyIntentPath(r.path)) != nil
		}
		return errSidecarFile
	}
	if renamed && stamp == (fileStamp{}) {
		err = errRegistry
	}
	if err == nil {
		err = r.guardMissingSnapshot(stamp)
	}
	if err != nil {
		if renamed || replaced || intent != nil {
			if intent != nil {
				r.retainDecisionBindings(intent.PreviousBindings, intent.Bindings)
			}
			_ = r.restoreDecisionBindings()
			r.pending = true
		}
		_ = r.rejectDecisionReload(stamp, err)
		if confirmedConflict {
			return ErrRegistryConflict
		}
		if renamed || replaced {
			return ErrRepairPending
		}
		return errSidecarFile
	}

	blocked, resolvedIntent, secretErr := r.reconcileMutation(ctx, loaded, true)
	_, bindingErr := r.persistDecisionBindings(loaded, resolvedIntent)
	if bindingErr != nil || secretErr != nil && blocked == "" {
		blocked = blockAllRegistrations
	}
	r.replaceUnavailable(loaded, blocked)
	r.pending = secretErr != nil || bindingErr != nil || writeErr != nil && replaced
	code := ""
	if secretErr != nil {
		code = secretsWarning
	} else if r.pending {
		code = registryWarning
	}
	r.record(stamp, code)
	if confirmedConflict {
		return ErrRegistryConflict
	}
	if r.pending {
		return ErrRepairPending
	}
	return nil
}

// A cooperating writer always replaces the registry inode. Verify a changed
// file before using a live generation, even before the next watcher tick.
func (r *Registry) revisionCurrent(entry Entry) bool {
	stamp := r.diskStamp.Load()
	info, err := os.Lstat(r.path)
	if stamp != nil && err == nil {
		stat := info.Sys().(*syscall.Stat_t)
		if stamp.inode == stat.Ino && stamp.device == uint64(stat.Dev) &&
			stamp.modified.Equal(info.ModTime()) && stamp.size == info.Size() && stamp.mode == info.Mode() {
			return true
		}
	}
	entries, actual, err := r.read()
	if err != nil {
		var rejected *BindingError
		return errors.As(err, &rejected)
	}
	return actual != (fileStamp{}) && slices.ContainsFunc(entries, func(loaded Entry) bool {
		return loaded.Name == entry.Name && loaded.revision == entry.revision
	})
}

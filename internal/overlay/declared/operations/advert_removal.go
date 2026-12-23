package operations

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"golang.org/x/sys/unix"
)

func withAdvertRetentionLock(dir string, fn func() error) error {
	path := advertRetentionPath(dir) + ".lock"
	const flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	fd, err := unix.Open(path, flags|unix.O_CREAT|unix.O_EXCL, 0o640)
	created := err == nil
	if errors.Is(err, unix.EEXIST) {
		fd, err = unix.Open(path, flags, 0)
	}
	if err != nil {
		return errAdvertRetention
	}
	f := os.NewFile(uintptr(fd), "advert retention lock")
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errAdvertRetention
	}
	if created && os.Geteuid() == 0 {
		uid, gid, err := dataDirectoryOwner(filepath.Dir(path))
		if err != nil || f.Chown(uid, gid) != nil {
			return errAdvertRetention
		}
	}
	for {
		err = unix.Flock(fd, unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return errAdvertRetention
	}
	return fn()
}

func advertRemovalPath(dir string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(dir)), "declared-advert-removals.json")
}

// ReadAdvertRemovals returns removal intents whose declaration is absent.
// An intent is written before unlinking, so an interrupted remove can be
// retried and a new declaration with the same manager takes precedence.
func ReadAdvertRemovals(dir string) ([]AdvertNames, error) {
	names, err := readAdvertNames(advertRemovalPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return appliedAdvertRemovals(dir, names)
}

func appliedAdvertRemovals(dir string, names []AdvertNames) ([]AdvertNames, error) {
	var applied []AdvertNames
	for _, pair := range names {
		if pair.Manager == "" {
			return nil, errAdvertRetention
		}
		if !pair.Removed {
			continue
		}
		_, err := os.Lstat(filepath.Join(dir, pair.Manager+".json"))
		if errors.Is(err, os.ErrNotExist) {
			applied = append(applied, pair)
		} else if err != nil {
			return nil, errAdvertRetention
		}
	}
	return applied, nil
}

// PruneAdvertRemovals discards applied intents for which the discovery records
// are gone. Clear any corresponding retention entries before removing the
// intents, so an interrupted prune cannot make a removed topic look retained.
func PruneAdvertRemovals(dir string, completed func([]AdvertNames) ([]AdvertNames, error)) ([]AdvertNames, error) {
	applied, err := ReadAdvertRemovals(dir)
	if err != nil || len(applied) == 0 {
		return nil, err
	}
	var done []AdvertNames
	err = withAdvertRetentionLock(dir, func() error {
		journal, err := readAdvertNames(advertRemovalPath(dir))
		if err != nil {
			return err
		}
		applied, err := appliedAdvertRemovals(dir, journal)
		if err != nil || len(applied) == 0 {
			return err
		}
		pruned, err := completed(applied)
		if err != nil || len(pruned) == 0 {
			return err
		}
		names, err := ReadAdvertRetention(dir)
		if err == nil {
			remaining := withoutRemovedAdvertNames(names, pruned)
			if len(remaining) != len(names) {
				if err := writeAdvertNames(advertRetentionPath(dir), remaining); err != nil {
					return err
				}
			}
		}
		// An unreadable checkpoint stays untouched. Its withdrawal pause
		// is independent of these entries, which no longer have adverts.
		done = pruned
		prunedSet := make(map[AdvertNames]bool, len(pruned))
		for _, pair := range pruned {
			prunedSet[pair] = true
		}
		remaining := slices.DeleteFunc(journal, func(pair AdvertNames) bool { return prunedSet[pair] })
		return writeAdvertNames(advertRemovalPath(dir), remaining)
	})
	return done, err
}

// Keep known manager/service bindings with the removal intents so a damaged
// retention record cannot erase the authority to remove a known service.
func checkpointAdvertBindings(dir string, names []AdvertNames, state State) error {
	journal, err := readAdvertNames(advertRemovalPath(dir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	previous := slices.Clone(journal)
	names = slices.Clone(names)
	owners := advertServiceOwners(state)
	active := make(map[string]bool, len(state.Loaded))
	for _, entry := range state.Loaded {
		active[entry.Manager] = true
		names = append(names, AdvertNames{Manager: entry.Manager, Service: entry.Service})
	}
	journal = currentAdvertBindings(journal, owners)
	journal = slices.DeleteFunc(journal, func(pair AdvertNames) bool {
		return pair.Removed && active[pair.Manager]
	})
	journal = slices.Compact(journal)
	for _, pair := range names {
		if serviceReassigned(pair, owners) {
			continue
		}
		if pair.Manager != "" && pair.Service != "" && !slices.ContainsFunc(journal, func(known AdvertNames) bool {
			return pair.Manager == known.Manager && pair.Service == known.Service
		}) {
			journal = append(journal, pair)
		}
	}
	if slices.Equal(previous, journal) {
		return nil
	}
	return writeAdvertNames(advertRemovalPath(dir), journal)
}

func removeWithAdvertRetention(manager, dir string) error {
	return withAdvertRetentionLock(dir, func() error {
		path := filepath.Join(dir, manager+".json")
		state := List(dir, nil)
		names, _ := ReadAdvertRetention(dir)
		journal, err := readAdvertNames(advertRemovalPath(dir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		pairs := make([]AdvertNames, 0, 1)
		owners := advertServiceOwners(state)
		for _, pair := range journal {
			if pair.Service != "" && !pair.Removed && owners[pair.Service] == "" {
				owners[pair.Service] = pair.Manager
			}
		}
		for _, pair := range currentAdvertBindings(append(names, journal...), owners) {
			if pair.Manager == manager {
				pairs = append(pairs, AdvertNames{Manager: manager, Service: pair.Service, Removed: true})
			}
		}
		for _, entry := range state.Loaded {
			if entry.Manager == manager {
				pairs = append(pairs, AdvertNames{Manager: manager, Service: entry.Service, Removed: true})
			}
		}
		_, err = os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) && (len(pairs) == 0 || slices.ContainsFunc(journal, func(pair AdvertNames) bool { return pair.Manager == manager && pair.Removed })) {
			return &RefusalError{Code: "not_found", Message: "declaration is not installed"}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if service := repairedAdvertService(manager, dir, names, pairs); err == nil && service != "" {
			for i := range pairs {
				if pairs[i].Service == "" {
					pairs[i].Service = service
				}
			}
		} else if err == nil && requiresAdvertBindingRepair(manager, dir, names, pairs) {
			return &RefusalError{Code: AdvertRetentionUnavailable, Message: "repair the declaration before withdrawing its advertisements"}
		}
		if len(pairs) == 0 {
			pairs = append(pairs, AdvertNames{Manager: manager, Removed: true})
		}
		journal = slices.DeleteFunc(journal, func(pair AdvertNames) bool { return pair.Manager == manager })
		for _, pair := range pairs {
			if !slices.Contains(journal, pair) {
				journal = append(journal, pair)
			}
		}
		if err := writeAdvertNames(advertRemovalPath(dir), journal); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := fsutil.SyncDir(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errAdvertRetention
		}
		return nil
	})
}

func advertServiceOwners(state State) map[string]string {
	owners := make(map[string]string, len(state.Loaded))
	for _, entry := range state.Loaded {
		owners[entry.Service] = entry.Manager
	}
	return owners
}

func serviceReassigned(pair AdvertNames, owners map[string]string) bool {
	owner := owners[pair.Service]
	return owner != "" && owner != pair.Manager
}

package nodepost

import (
	"errors"
	"path/filepath"
	"slices"
)

var ErrImportNotHeld = errors.New("nodepost_import_not_held")

// DropImport removes one imported v3.10.1 entry whose names could not be
// read. It requires the daemon lock, shows the entry before removing it,
// and never opens the wallet. Chain state stays with the wallet's monitor.
func (p *Poster) DropImport(lock *DirLock, txid string, show func(Entry) error) error {
	if lock == nil || lock.file == nil || lock.dir != filepath.Clean(p.dir) {
		return ErrDaemonRunning
	}
	return p.update(func(j *journal) error {
		i := slices.IndexFunc(j.Entries, func(e record) bool { return e.Kind == LegacyDelivery && e.Outcome == txid })
		if i < 0 || !j.Entries[i].LegacyNamesUnavailable() {
			return ErrImportNotHeld
		}
		if err := show(j.Entries[i]); err != nil {
			return err
		}
		j.Entries = slices.Delete(j.Entries, i, i+1)
		return nil
	})
}

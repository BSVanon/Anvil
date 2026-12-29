package sitewatch

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/fsutil"
)

func emptyFile() stateFile {
	return stateFile{Schema: 1, Sites: make(map[string]siteState), Delivered: make(map[string]receipt)}
}

func (s *Store) load() {
	s.file = emptyFile()
	raw, err := os.ReadFile(s.path)
	aside := s.path + ".corrupt"
	switch {
	case err == nil:
		var loaded stateFile
		if json.Unmarshal(raw, &loaded) == nil && loaded.valid() {
			s.file = s.prune(loaded)
			s.writtenReceipts = maps.Clone(s.file.Delivered)
			s.writtenSites, s.writtenDeliveries = len(loaded.Sites), len(loaded.Delivered)
			s.dirty = len(s.file.Sites) != len(loaded.Sites) || len(s.file.Delivered) != len(loaded.Delivered)
			return
		}
	case errors.Is(err, os.ErrNotExist):
		// A previous open may have moved the bad file aside before a reset
		// could be written. Retain the reset across that restart window.
		if _, err := os.Stat(aside); errors.Is(err, os.ErrNotExist) {
			return
		}
	}

	if !errors.Is(err, os.ErrNotExist) {
		// If quarantine fails, keep the reset active and allow the atomic
		// writer to retry once storage is available.
		_ = os.Rename(s.path, aside)
	}
	epoch := uint64(max(1, s.now().Unix()))
	for _, name := range s.names {
		s.file.Sites[name] = siteState{Origin: s.origins[name], Epoch: epoch}
		s.pendingState[name] = true
	}
	s.dirty = len(s.names) != 0
}

func (f stateFile) valid() bool {
	if f.Schema != 1 || f.Sites == nil || f.Delivered == nil ||
		len(f.Sites) > maxSites || len(f.Delivered) > maxReceipts {
		return false
	}
	for _, site := range f.Sites {
		n := len(site.Unacked)
		if site.Origin == "" || n > maxUnacked ||
			(site.Acked == "" && site.Epoch == 0) ||
			(n == 0 && (site.LastSeen != site.Acked || site.Expired)) ||
			(n > 0 && (site.LastSeen == "" || site.Epoch == 0 || site.Unacked[n-1] != site.LastSeen)) {
			return false
		}
	}
	for key, rec := range f.Delivered {
		if id, subject, ok := splitSubject(key); !ok || subjectKey(id, subject) != key || !validStatus(rec.Status) {
			return false
		}
	}
	return true
}

func (s *Store) prune(loaded stateFile) stateFile {
	active := emptyFile()
	changed := make(map[string]bool)
	for name, state := range loaded.Sites {
		origin := s.origins[name]
		if origin == state.Origin {
			active.Sites[name] = state
		} else if origin != "" {
			changed[versionSubject(name)] = true
		}
	}
	for key, rec := range loaded.Delivered {
		if _, configured := s.owners[key]; configured && !changed[key] {
			active.Delivered[key] = rec
		}
	}
	return active
}

// persist installs a candidate only when the atomic writer replaced the file.
func (s *Store) persist(next stateFile) fsutil.Durability {
	data, err := json.Marshal(next)
	if err != nil {
		return fsutil.NotWritten
	}
	if err = os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fsutil.NotWritten
	}
	result := fsutil.Classify(s.write(s.path, data, fsutil.WriteOptions{Perm: 0o600, UID: -1, GID: -1}))
	if result == fsutil.NotWritten {
		return result
	}
	if result == fsutil.Uncertain {
		s.siteFloor = max(s.siteFloor, s.writtenSites, len(next.Sites))
		s.receiptFloor = max(s.receiptFloor, s.writtenDeliveries, len(next.Delivered))
	}
	s.writtenReceipts = maps.Clone(next.Delivered)
	s.writtenSites, s.writtenDeliveries = len(next.Sites), len(next.Delivered)
	s.file = next
	s.unsure = result == fsutil.Uncertain
	s.dirty = s.unsure
	clear(s.pendingState)
	clear(s.pendingDelivery)
	return result
}

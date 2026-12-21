package sidecar

import (
	"crypto/sha256"
	"maps"
	"sync"
)

// secretSnapshot is the in-memory copy request authentication reads, so a
// control request never parses the secrets file. The registry refreshes it on
// every reload and when the file changes on disk (a rotation by another
// process).
type secretSnapshot struct {
	mu     sync.RWMutex
	byName map[string]credential
	digest [sha256.Size]byte
}

// refreshIfChanged compares the bytes read from the private file. An invalid
// read clears the snapshot even if the content digest happened to stay the same.
func (s *Secrets) refreshIfChanged() {
	retired, err := s.readRetirements()
	all, stamp, _ := s.readStamped()
	if err != nil {
		all = nil
	} else {
		for name, key := range all {
			if retired.contains(name, key.Key) {
				delete(all, name)
			}
		}
	}
	s.snapshot.mu.Lock()
	defer s.snapshot.mu.Unlock()
	if s.snapshot.digest != stamp.digest || !maps.Equal(s.snapshot.byName, all) || (s.snapshot.byName == nil) != (all == nil) {
		s.snapshot.byName, s.snapshot.digest = all, stamp.digest
	}
}

// snapshotSecret answers from memory.
func (s *Secrets) snapshotSecret(entry Entry) (string, bool) {
	s.snapshot.mu.RLock()
	defer s.snapshot.mu.RUnlock()
	key := s.snapshot.byName[entry.Name]
	return key.Key, key.matches(entry)
}

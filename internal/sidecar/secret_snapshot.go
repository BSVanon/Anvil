package sidecar

import "sync"

// A snapshot is published from the same state as the active registry.
// Published maps are immutable.
type secretSnapshot struct {
	mu     sync.RWMutex
	byName map[string]credential
}

func (s *Secrets) setSnapshot(all map[string]credential) {
	s.snapshot.mu.Lock()
	s.snapshot.byName = all
	s.snapshot.mu.Unlock()
}

func (s *Secrets) refreshIfChanged() {
	all, _ := s.read()
	s.setSnapshot(all)
}

func (s *Secrets) snapshotSecret(entry Entry) (string, bool) {
	s.snapshot.mu.RLock()
	defer s.snapshot.mu.RUnlock()
	key := s.snapshot.byName[entry.Name]
	return key.Key, key.matches(entry)
}

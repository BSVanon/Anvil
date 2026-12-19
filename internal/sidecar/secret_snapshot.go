package sidecar

import (
	"os"
	"sync"
	"syscall"
	"time"
)

// secretSnapshot is the in-memory copy request authentication reads, so a
// control request never parses the secrets file. The registry refreshes it on
// every reload and when the file changes on disk (a rotation by another
// process).
type secretSnapshot struct {
	mu    sync.RWMutex
	byKey map[string]string
	sig   secretFileSig
}

type secretFileSig struct {
	modified time.Time
	size     int64
	inode    uint64
}

func (s *Secrets) fileSig() secretFileSig {
	info, err := os.Lstat(s.path)
	if err != nil {
		return secretFileSig{}
	}
	sig := secretFileSig{modified: info.ModTime(), size: info.Size()}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		sig.inode = stat.Ino
	}
	return sig
}

// refresh re-reads the file into the snapshot. An unreadable file leaves it
// empty, so authentication fails closed.
func (s *Secrets) refresh() {
	sig := s.fileSig()
	all, _ := s.read()
	s.snapshot.mu.Lock()
	s.snapshot.byKey, s.snapshot.sig = all, sig
	s.snapshot.mu.Unlock()
}

// refreshIfChanged costs one stat; the registry calls it on its one-second tick.
func (s *Secrets) refreshIfChanged() {
	s.snapshot.mu.RLock()
	same := s.snapshot.sig == s.fileSig()
	s.snapshot.mu.RUnlock()
	if !same {
		s.refresh()
	}
}

// snapshotSecret answers from memory.
func (s *Secrets) snapshotSecret(name string) (string, bool) {
	s.snapshot.mu.RLock()
	defer s.snapshot.mu.RUnlock()
	secret := s.snapshot.byKey[name]
	return secret, secret != ""
}

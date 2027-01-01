package headers

import (
	"crypto/rand"
	"encoding/binary"
	"sync"

	p2pwire "github.com/libsv/go-p2p/chaincfg/chainhash"
)

// Generation identifies a Store instance and counts its non-extension changes.
type Generation struct{ Boot, N uint64 }

// TipRef is a comparable reference to the active chain. Within a Store, equal
// refs at two instants mean the active chain did not change in between. An
// extension changes the height and hash. A rollback or adopted reorg advances
// N, so rolling back and re-adding the same headers changes the ref. N is an
// in-memory uint64 and cannot wrap in practice. Each Store draws a fresh
// random Boot value, including when an existing store is reopened.
type TipRef struct {
	Height uint32
	Hash   p2pwire.Hash
	Gen    Generation
}

type chainGen struct {
	once sync.Once
	boot uint64
	n    uint64 // guarded by Store.mu
}

// TipRef returns the active tip and generation from one read-lock hold.
func (s *Store) TipRef() (TipRef, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tipRefLocked()
}

// HeaderAtHeightRef returns the raw header at h and the active tip reference
// from one read-lock hold.
func (s *Store) HeaderAtHeightRef(h uint32) ([]byte, TipRef, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	raw, err := s.db.Get(heightToKey(prefixHeader, h), nil)
	if err != nil {
		return nil, TipRef{}, err
	}
	ref, err := s.tipRefLocked()
	if err != nil {
		return nil, TipRef{}, err
	}
	return raw, ref, nil
}

// tipRefLocked requires s.mu to be held for reading or writing.
func (s *Store) tipRefLocked() (TipRef, error) {
	hash, err := s.hashAtHeight(s.tip)
	if err != nil {
		return TipRef{}, err
	}
	s.gen.once.Do(func() {
		var boot [8]byte
		rand.Read(boot[:]) // A failure terminates the process before a ref is issued.
		s.gen.boot = binary.BigEndian.Uint64(boot[:])
	})
	return TipRef{Height: s.tip, Hash: *hash, Gen: Generation{Boot: s.gen.boot, N: s.gen.n}}, nil
}

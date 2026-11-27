package headers

import (
	"bytes"
	"encoding/binary"
	"fmt"

	p2pwire "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// HashAtHeight returns the block hash at the given height.
func (s *Store) HashAtHeight(height uint32) (*p2pwire.Hash, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hashAtHeight(height)
}

func (s *Store) hashAtHeight(height uint32) (*p2pwire.Hash, error) {
	raw, err := s.db.Get(heightToKey(prefixHeader, height), nil)
	if err != nil {
		return nil, err
	}
	var hdr wire.BlockHeader
	if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	h := hdr.BlockHash()
	return &h, nil
}

// HeightForHash returns the height for a given block hash, or an error if not found.
func (s *Store) HeightForHash(hash *p2pwire.Hash) (uint32, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := append(append([]byte{}, prefixHash...), hash[:]...)
	val, err := s.db.Get(key, nil)
	if err != nil {
		return 0, err
	}
	if len(val) != 4 {
		return 0, fmt.Errorf("invalid hash height index value length: got %d, want 4", len(val))
	}
	return binary.BigEndian.Uint32(val), nil
}

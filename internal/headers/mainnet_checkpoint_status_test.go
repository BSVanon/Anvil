package headers

import (
	"reflect"
	"testing"

	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// legacyCheckpointStatus is CheckpointStatus as it was before the testnet
// fixed checkpoints (09ec900f): it reads the one checkpoint, s.rules.checkpoint.
func legacyCheckpointStatus(s *Store) CheckpointStatus {
	s.mu.RLock()
	cp := s.rules.checkpoint
	reached := s.tip >= cp.height
	var stored chainhash.Hash
	var err error
	if reached {
		hdr, _, readErr := s.readStoredHeader(cp.height)
		if err = readErr; err == nil {
			stored = hdr.BlockHash()
		}
	}
	s.mu.RUnlock()
	st := CheckpointStatus{Height: cp.height, Hash: cp.hash.String(), State: CheckpointNotReached}
	switch {
	case !reached:
	case err != nil:
		st.State, st.Error = CheckpointUnreadable, publicErrorText(err)
	case stored == cp.hash:
		ok := true
		st.OK, st.State = &ok, CheckpointMatch
	default:
		ok := false
		st.OK, st.State, st.StoredHash = &ok, CheckpointMismatch, stored.String()
	}
	return st
}

// TestMainnetCheckpointStatusUnchanged: on mainnet CheckpointStatus answers
// exactly as it did at 09ec900f for every store state the checkpoint tests
// use: empty, one block short, at the checkpoint, a wrong block there, and a
// block that cannot be read.
func TestMainnetCheckpointStatusUnchanged(t *testing.T) {
	c := loadRealChain(t)
	cp := uint32(mainnetCheckpointHeight)
	captureLog(t)
	branch := relinked(c.at(cp-1).BlockHash(), c.span(cp, 976301), 0x01)
	mismatchSeed := append(append([]*wire.BlockHeader{}, c.span(c.first, cp-1)...), branch[:len(branch)-1]...)
	atCheckpoint := func() *Store { return openSeededStore(t, productionStore, c.first, c.span(c.first, cp+50)) }
	for name, s := range map[string]*Store{
		"empty":         tmpStore(t),
		"one short":     openSeededStore(t, productionStore, c.first, c.span(c.first, cp-1)),
		"at checkpoint": openSeededStore(t, productionStore, c.first, c.span(c.first, cp)),
		"above":         atCheckpoint(),
		"wrong block":   openSeededStore(t, hashSkipStore, c.first, mismatchSeed),
		"missing block": func() *Store { s := atCheckpoint(); _ = s.db.Delete(heightToKey(prefixHeader, cp), nil); return s }(),
		"undecodable": func() *Store {
			s := atCheckpoint()
			_ = s.db.Put(heightToKey(prefixHeader, cp), make([]byte, 79), nil)
			return s
		}(),
	} {
		got, want := s.CheckpointStatus(), legacyCheckpointStatus(s)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v (as at 09ec900f)", name, got, want)
		}
	}
}

package capbox

// Pool byte accounting. Two totals live in the store, next to the data they
// count: the bytes one owner's pools hold (items and fallbacks together) and
// the bytes every pool on the node holds. Each is changed in the same LevelDB
// batch as the write that changes the data, so a crash or a failed write
// leaves both or neither and the totals cannot drift.
//
// A write that adds bytes is refused whole when it would pass either cap. A
// cap lowered below what is stored refuses new bytes; stored items stay.

import (
	"encoding/binary"
	"errors"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func (s *Store) readSum(key []byte) (int64, error) {
	raw, err := s.db.Get(key, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if len(raw) != 8 {
		return 0, nil
	}
	return int64(binary.BigEndian.Uint64(raw)), nil
}

func sumValue(n int64) []byte {
	if n < 0 {
		n = 0
	}
	raw := make([]byte, 8)
	binary.BigEndian.PutUint64(raw, uint64(n))
	return raw
}

// commitPool applies batch together with delta bytes added to owner's total
// and the node's. Callers hold owner's lock. A positive delta is checked
// against both caps first: the owner's (ErrPoolFull) then the node's
// (ErrPoolStoreFull). sync makes the write durable before it returns.
func (s *Store) commitPool(batch *leveldb.Batch, owner string, delta int64, sync bool) error {
	s.pools.sumMu.Lock()
	defer s.pools.sumMu.Unlock()
	ownerSum, err := s.readSum(poolOwnerSumKey(owner))
	if err != nil {
		return err
	}
	nodeSum, err := s.readSum(poolNodeSumKey())
	if err != nil {
		return err
	}
	if delta > 0 {
		if ownerSum+delta > s.opts.PoolOwnerMaxBytes {
			return ErrPoolFull
		}
		if nodeSum+delta > s.opts.PoolMaxStoreBytes {
			return ErrPoolStoreFull
		}
	}
	if delta != 0 {
		batch.Put(poolOwnerSumKey(owner), sumValue(ownerSum+delta))
		batch.Put(poolNodeSumKey(), sumValue(nodeSum+delta))
	}
	if hook := s.pools.writeHook; hook != nil {
		hook(sync)
	}
	if fail := s.pools.writeError; fail != nil {
		if err := fail(); err != nil {
			return err
		}
	}
	return s.db.Write(batch, &opt.WriteOptions{Sync: sync})
}

// PoolBytes reports the bytes the owner's pools hold and the bytes all pools
// on the node hold.
func (s *Store) PoolBytes(owner string) (ownerBytes, nodeBytes int64, err error) {
	s.pools.sumMu.Lock()
	defer s.pools.sumMu.Unlock()
	if ownerBytes, err = s.readSum(poolOwnerSumKey(owner)); err != nil {
		return 0, 0, err
	}
	nodeBytes, err = s.readSum(poolNodeSumKey())
	return ownerBytes, nodeBytes, err
}

// PoolTotals is the node's stored pool bytes against the cap on them.
type PoolTotals struct {
	Bytes    int64 `json:"bytes"`
	Cap      int64 `json:"cap"`
	OwnerCap int64 `json:"owner_cap"`
}

// PoolTotals reports the bytes every pool on the node holds, with the node
// cap and the per-owner cap they are checked against.
func (s *Store) PoolTotals() (PoolTotals, error) {
	s.pools.sumMu.Lock()
	defer s.pools.sumMu.Unlock()
	nodeBytes, err := s.readSum(poolNodeSumKey())
	return PoolTotals{Bytes: nodeBytes, Cap: s.opts.PoolMaxStoreBytes, OwnerCap: s.opts.PoolOwnerMaxBytes}, err
}

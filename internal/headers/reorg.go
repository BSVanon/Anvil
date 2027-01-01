package headers

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	p2pwire "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/syndtr/goleveldb/leveldb"
)

// Rollback removes headers from the tip back to the given height (inclusive).
// Used during reorg when a competing chain has more cumulative work.
func (s *Store) Rollback(toHeight uint32) error {
	s.chainWrites.Lock()
	defer s.chainWrites.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	if toHeight >= s.tip {
		return fmt.Errorf("rollback target %d >= current tip %d", toHeight, s.tip)
	}

	batch := new(leveldb.Batch)
	rollbackWork := new(big.Int)

	for h := s.tip; h > toHeight; h-- {
		raw, err := s.db.Get(heightToKey(prefixHeader, h), nil)
		if err != nil {
			return fmt.Errorf("read header at %d for rollback: %w", h, err)
		}
		var hdr wire.BlockHeader
		if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
			return fmt.Errorf("deserialize header at %d: %w", h, err)
		}

		blockHash := hdr.BlockHash()
		rollbackWork.Add(rollbackWork, WorkForHeader(&hdr))

		batch.Delete(heightToKey(prefixHeader, h))
		batch.Delete(append(append([]byte{}, prefixHash...), blockHash[:]...))
		batch.Delete(heightToKey(prefixMerkle, h))
	}

	tipBytes := make([]byte, 4)
	binary.BigEndian.PutUint32(tipBytes, toHeight)
	batch.Put(keyTip, tipBytes)

	newWork := new(big.Int).Sub(s.work, rollbackWork)
	batch.Put(keyWork, newWork.Bytes())

	if err := s.db.Write(batch, nil); err != nil {
		return fmt.Errorf("rollback write: %w", err)
	}

	s.tip = toHeight
	s.work = newWork
	s.gen.n++
	return nil
}

// ReorgTo attempts to adopt a competing chain delivered as a batch of headers
// that fork below the current tip — the case the strict AddHeaders path reports
// as ErrPrevHashMismatch. It locates the fork point from headers[0].PrevBlock,
// validates the batch (linkage + the header rules in rules.go), and adopts it
// (atomically rolling back the orphaned tip range and writing the new chain in
// one LevelDB batch) ONLY if the resulting chain has strictly more cumulative
// work — Bitcoin's most-work rule. A fork deeper than maxReorgDepth, or a fork
// point we don't have, is refused so a broken/hostile peer cannot force an
// unbounded rollback or trick us onto a lighter chain. A heavier chain that
// would take the checkpoint block off the chain is refused too.
//
// Returns adopted=true when the new chain was committed; adopted=false when the
// competing chain was valid but not heavier (current chain kept). A non-nil
// error means the batch was unusable (unknown/too-deep fork, a header failing
// a header rule, or a chain without the checkpoint block) — the caller
// surfaces it for operator/doctor handling.
func (s *Store) ReorgTo(headers []*wire.BlockHeader) (adopted bool, forkHeight uint32, err error) {
	// Registered before the unlock, so it runs after it (see AddHeaders).
	var rc *ruleCheck
	defer func() { s.finishRuleCheck(rc) }()

	s.chainWrites.Lock()
	defer s.chainWrites.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(headers) == 0 {
		return false, 0, errors.New("reorg: empty header batch")
	}

	// Locate the fork point: the height at which headers[0] attaches.
	forkHash := headers[0].PrevBlock
	fhBytes, err := s.db.Get(append(append([]byte{}, prefixHash...), forkHash[:]...), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return false, 0, fmt.Errorf("reorg: fork point %s not in store", forkHash.String())
	}
	if err != nil {
		return false, 0, fmt.Errorf("reorg: lookup fork point: %w", err)
	}
	forkHeight = binary.BigEndian.Uint32(fhBytes)

	if forkHeight >= s.tip {
		// Fork point is at/above the tip — not a below-tip reorg; nothing to do.
		return false, forkHeight, nil
	}
	if s.tip-forkHeight > maxReorgDepth {
		return false, forkHeight, fmt.Errorf("reorg: depth %d exceeds max %d", s.tip-forkHeight, maxReorgDepth)
	}

	// Validate the incoming chain from the fork point and sum its work.
	rc = s.newRuleCheck(forkHeight+1, len(headers), forkHash)
	prevHash := forkHash
	newBatchWork := new(big.Int)
	for i, hdr := range headers {
		if hdr.PrevBlock != prevHash {
			return false, forkHeight, fmt.Errorf("reorg: header %d does not link at height %d", i, forkHeight+uint32(i)+1)
		}
		if err := rc.check(hdr); err != nil {
			return false, forkHeight, fmt.Errorf("reorg: header %d at height %d: %w", i, forkHeight+uint32(i)+1, err)
		}
		newBatchWork.Add(newBatchWork, WorkForHeader(hdr))
		bh := hdr.BlockHash()
		prevHash = bh
	}

	// Work we would discard by rolling back to the fork point.
	discardedWork := new(big.Int)
	for h := forkHeight + 1; h <= s.tip; h++ {
		raw, err := s.db.Get(heightToKey(prefixHeader, h), nil)
		if err != nil {
			return false, forkHeight, fmt.Errorf("reorg: read header at %d: %w", h, err)
		}
		var hdr wire.BlockHeader
		if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
			return false, forkHeight, fmt.Errorf("reorg: deserialize header at %d: %w", h, err)
		}
		discardedWork.Add(discardedWork, WorkForHeader(&hdr))
	}

	// Most-work rule: adopt only if the competing chain is strictly heavier.
	if newBatchWork.Cmp(discardedWork) <= 0 {
		return false, forkHeight, nil
	}
	if err := s.checkCheckpointKept(rc); err != nil {
		return false, forkHeight, fmt.Errorf("reorg: %w", err)
	}

	// Adopt atomically: delete the orphaned tip range, write the new chain,
	// update tip + cumulative work — all in one batch. Deletes are queued
	// before Puts, so any height present in both resolves to the new header.
	batch := new(leveldb.Batch)
	// Captured here, not reconstructed later: once this batch commits, these
	// headers are gone from the store, so a ReorgNotice subscriber could
	// never look them up afterward.
	orphaned := make([]p2pwire.Hash, 0, s.tip-forkHeight)
	for h := s.tip; h > forkHeight; h-- {
		raw, err := s.db.Get(heightToKey(prefixHeader, h), nil)
		if err != nil {
			return false, forkHeight, fmt.Errorf("reorg: read old header at %d: %w", h, err)
		}
		var hdr wire.BlockHeader
		if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
			return false, forkHeight, fmt.Errorf("reorg: deserialize old header at %d: %w", h, err)
		}
		oldHash := hdr.BlockHash()
		orphaned = append(orphaned, oldHash)
		batch.Delete(heightToKey(prefixHeader, h))
		batch.Delete(append(append([]byte{}, prefixHash...), oldHash[:]...))
		batch.Delete(heightToKey(prefixMerkle, h))
	}

	height := forkHeight + 1
	for _, hdr := range headers {
		var buf bytes.Buffer
		if err := hdr.Serialize(&buf); err != nil {
			return false, forkHeight, fmt.Errorf("reorg: serialize header at %d: %w", height, err)
		}
		bh := hdr.BlockHash()
		heightBytes := make([]byte, 4)
		binary.BigEndian.PutUint32(heightBytes, height)
		batch.Put(heightToKey(prefixHeader, height), buf.Bytes())
		batch.Put(append(append([]byte{}, prefixHash...), bh[:]...), heightBytes)
		batch.Put(heightToKey(prefixMerkle, height), hdr.MerkleRoot[:])
		height++
	}
	newTip := height - 1

	// New cumulative work = (work at fork) + new batch
	//                     = (current work - discarded) + new batch.
	newWork := new(big.Int).Sub(s.work, discardedWork)
	newWork.Add(newWork, newBatchWork)

	tipBytes := make([]byte, 4)
	binary.BigEndian.PutUint32(tipBytes, newTip)
	batch.Put(keyTip, tipBytes)
	batch.Put(keyWork, newWork.Bytes())

	if err := s.db.Write(batch, nil); err != nil {
		return false, forkHeight, fmt.Errorf("reorg: write batch: %w", err)
	}
	s.tip = newTip
	s.work = newWork
	s.gen.n++
	rc.committed = true
	s.reorgFeed.publish(ReorgNotice{ForkHeight: forkHeight, NewTip: newTip, OrphanedHashes: orphaned})
	s.tipFeed.publish(newTip)
	if events := s.sidecarEvents.Load(); events != nil {
		events.reorg(newTip, &prevHash, len(orphaned))
		events.tip(newTip, &prevHash)
	}
	return true, forkHeight, nil
}

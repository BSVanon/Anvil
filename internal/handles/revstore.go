package handles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	revMetaKey = "hdl:meta"
	revCap     = 20_000
	revOrdMax  = 128
	revSeqEnd  = 1 << 63
	revDepth   = 144 // headers.maxReorgDepth
)

var errRevRecord = errors.New("handles: invalid revocation record")

type revMeta struct {
	Version int     `json:"v"`
	Active  uint32  `json:"active"`
	Old     *uint32 `json:"old"`
}

type revMark struct {
	Height uint32         `json:"h"`
	Hash   chainhash.Hash `json:"hash"`
}

type revEntry struct {
	Seq      uint64         `json:"seq"`
	Bindings []spendBinding `json:"bindings"`
	Overflow bool           `json:"overflow"`
	Dispute  *revMark       `json:"dispute"`
	Clear    *revMark       `json:"clear"`
}

// RevocationStore owns the handles namespace on one overlay database.
type RevocationStore struct {
	db     RevocationDB
	prefix string

	mu          sync.Mutex
	count       int
	next        uint64
	cold        atomic.Bool
	suspect     atomic.Bool
	refusals    atomic.Uint64
	cleanupDone chan struct{}
}

// OpenRevocationStore recounts synchronously. The context stops old-generation
// cleanup when the overlay database is shutting down.
func OpenRevocationStore(ctx context.Context, db RevocationDB) *RevocationStore {
	s := &RevocationStore{db: db, cleanupDone: make(chan struct{})}
	meta, warm := s.open()
	s.prefix = revPrefix(meta.Active)
	s.cold.Store(!warm)
	if meta.Old != nil {
		go s.cleanup(ctx, meta.Active)
	} else {
		close(s.cleanupDone)
	}
	return s
}

func revPrefix(gen uint32) string { return fmt.Sprintf("hdl:g%08x:", gen) }

func (s *RevocationStore) open() (revMeta, bool) {
	var meta revMeta
	raw, err := s.db.Get([]byte(revMetaKey), nil)
	if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
		return meta, false
	}
	// Require an explicit active generation, including for generation zero.
	var fields struct {
		Active *uint32 `json:"active"`
	}
	valid := len(raw) <= 256 && json.Unmarshal(raw, &meta) == nil && json.Unmarshal(raw, &fields) == nil &&
		fields.Active != nil && meta.Version == 1 && (meta.Old == nil || *meta.Old < meta.Active)
	if !valid {
		gen, found, ok := s.lastGeneration()
		if !ok {
			return revMeta{}, false
		}
		if found {
			return s.switchGeneration(gen)
		}
		meta = revMeta{Version: 1}
		if !s.writeMeta(meta) {
			return revMeta{}, false
		}
	}
	if meta.Active == math.MaxUint32 {
		return meta, false
	}
	count, maxSeq, ok := s.recount(revPrefix(meta.Active))
	if maxSeq >= revSeqEnd-1 {
		return meta, false
	}
	if !ok {
		if meta.Old != nil {
			return meta, false
		}
		return s.switchGeneration(meta.Active)
	}
	s.count, s.next = count, maxSeq+1
	return meta, true
}

func (s *RevocationStore) lastGeneration() (uint32, bool, bool) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte("hdl:g")), nil)
	defer iter.Release()
	if iter.Last() {
		key := string(iter.Key())
		if len(key) < len(revPrefix(0)) || key[13] != ':' {
			return 0, false, false
		}
		gen, err := strconv.ParseUint(key[5:13], 16, 32)
		return uint32(gen), true, err == nil
	}
	if iter.Error() != nil {
		return 0, false, false
	}
	all := s.db.NewIterator(util.BytesPrefix([]byte("hdl:")), nil)
	defer all.Release()
	found := all.First()
	return 0, found, all.Error() == nil
}

func (s *RevocationStore) switchGeneration(old uint32) (revMeta, bool) {
	if old == math.MaxUint32 {
		return revMeta{}, false
	}
	meta := revMeta{Version: 1, Active: old + 1, Old: &old}
	if !s.writeMeta(meta) {
		return revMeta{}, false
	}
	// seq strictly increases within a generation. A switch happens only at
	// open, before any decision, and no decision or gate reads the old generation.
	s.next = 1
	return meta, meta.Active != math.MaxUint32
}

func putRevMeta(batch *leveldb.Batch, meta revMeta) {
	raw, _ := json.Marshal(meta)
	batch.Put([]byte(revMetaKey), raw)
}

func (s *RevocationStore) writeMeta(meta revMeta) bool {
	batch := new(leveldb.Batch)
	putRevMeta(batch, meta)
	return s.write(batch, true)
}

func readRevEntry(db RevocationSnapshot, prefix, key string) (revEntry, error) {
	var entry revEntry
	raw, err := db.Get([]byte(prefix+"rev:"+key), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return entry, nil
	}
	if err != nil {
		return entry, err
	}
	if len(raw) > 4096 || json.Unmarshal(raw, &entry) != nil || entry.Seq == 0 ||
		len(entry.Bindings) == 0 || len(entry.Bindings) > 4 || entry.Dispute != nil && entry.Clear != nil {
		return revEntry{}, errRevRecord
	}
	for _, binding := range entry.Bindings {
		if len(binding.Spender) != 64 || binding.Vin < 0 || binding.Hash == (chainhash.Hash{}) {
			return revEntry{}, errRevRecord
		}
		if _, err := chainhash.NewHashFromStr(binding.Spender); err != nil {
			return revEntry{}, errRevRecord
		}
	}
	return entry, nil
}

func ordKey(prefix string, seq uint64) []byte { return fmt.Appendf(nil, "%sord:%016x", prefix, seq) }

func (s *RevocationStore) recount(prefix string) (count int, maxSeq uint64, ok bool) {
	ord := s.db.NewIterator(util.BytesPrefix([]byte(prefix+"ord:")), nil)
	defer ord.Release()
	for ord.Next() {
		count++
		if count > revCap || len(ord.Value()) > revOrdMax {
			return count, maxSeq, false
		}
		key := string(ord.Value())
		op, err := transaction.OutpointFromString(key)
		if err != nil || op.String() != key {
			return count, maxSeq, false
		}
		entry, err := readRevEntry(s.db, prefix, key)
		if err != nil || entry.Seq == 0 || !bytes.Equal(ord.Key(), ordKey(prefix, entry.Seq)) {
			return count, maxSeq, false
		}
		maxSeq = max(maxSeq, entry.Seq)
	}
	if ord.Error() != nil {
		return count, maxSeq, false
	}
	// Each distinct ordinal above proves one distinct rev key. Equal counts
	// therefore prove the reverse link without another round of point reads.
	rev := s.db.NewIterator(util.BytesPrefix([]byte(prefix+"rev:")), nil)
	defer rev.Release()
	seen := 0
	for rev.Next() {
		seen++
		if seen > count {
			return count, maxSeq, false
		}
	}
	return count, maxSeq, rev.Error() == nil && seen == count
}

func (s *RevocationStore) cleanup(ctx context.Context, active uint32) {
	defer close(s.cleanupDone)
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if !s.cleanupBatch(active) {
				return
			}
			timer.Reset(100 * time.Millisecond)
		}
	}
}

func (s *RevocationStore) cleanupBatch(active uint32) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.suspect.Load() {
		return false
	}
	batch := new(leveldb.Batch)
	iter := s.db.NewIterator(&util.Range{Start: []byte("hdl:g"), Limit: []byte(s.prefix)}, nil)
	for batch.Len() < 512 && iter.Next() {
		batch.Delete(iter.Key())
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		s.suspect.Store(true)
		return false
	}
	if batch.Len() == 0 {
		// Clearing Old durably also persists the preceding deletion batches.
		s.writeMeta(revMeta{Version: 1, Active: active})
		return false
	}
	return s.write(batch, false)
}

func (s *RevocationStore) write(batch *leveldb.Batch, sync bool) bool {
	if err := s.db.Write(batch, &opt.WriteOptions{Sync: sync}); err != nil {
		s.suspect.Store(true)
		return false
	}
	return true
}

type revWrite uint8

const (
	revWritten revWrite = iota
	revSkipped
	revNotStored
)

func (s *RevocationStore) update(key string, entry revEntry, binding bool, tip headers.TipRef, chain revocationHeaders) revWrite {
	return s.updateStamped(key, entry, binding, tip, chain, &revChange{})
}

func (s *RevocationStore) updateStamped(key string, entry revEntry, binding bool, tip headers.TipRef, chain revocationHeaders, change *revChange) revWrite {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cold.Load() || s.suspect.Load() {
		return revNotStored
	}
	live, err := readRevEntry(s.db, s.prefix, key)
	if err != nil {
		s.suspect.Store(true)
		return revNotStored
	}
	if live.Seq != entry.Seq {
		return revSkipped
	}

	batch := new(leveldb.Batch)
	insert := live.Seq == 0
	var pending revChange
	if insert && s.count == revCap {
		pending.evictedKey, pending.evictedSeq = s.evict(batch, tip, chain)
		if pending.evictedSeq == 0 {
			if !s.suspect.Load() {
				s.refusals.Add(1)
			}
			return revNotStored
		}
		insert = false // replacement at capacity
	}
	if live.Seq != 0 {
		batch.Delete(ordKey(s.prefix, live.Seq))
	}
	entry.Seq = s.next
	raw, err := json.Marshal(&entry)
	if err != nil {
		s.suspect.Store(true)
		return revNotStored
	}
	batch.Put([]byte(s.prefix+"rev:"+key), raw)
	batch.Put(ordKey(s.prefix, entry.Seq), []byte(key))
	if !s.write(batch, binding) {
		return revNotStored
	}
	pending.entrySeq = entry.Seq
	*change = pending
	if insert {
		s.count++
	}
	s.next++
	if s.next == revSeqEnd {
		s.cold.Store(true)
	}
	return revWritten
}

func (s *RevocationStore) evict(batch *leveldb.Batch, tip headers.TipRef, chain revocationHeaders) (string, uint64) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(s.prefix+"ord:")), nil)
	defer iter.Release()
	for i := 0; i < 64 && iter.Next(); i++ {
		if len(iter.Value()) > revOrdMax {
			s.suspect.Store(true)
			return "", 0
		}
		key := string(iter.Value())
		entry, err := readRevEntry(s.db, s.prefix, key)
		if err != nil || entry.Seq == 0 || !bytes.Equal(iter.Key(), ordKey(s.prefix, entry.Seq)) {
			s.suspect.Store(true)
			return "", 0
		}
		if entry.settled(tip, chain) {
			batch.Delete(iter.Key())
			batch.Delete([]byte(s.prefix + "rev:" + key))
			return key, entry.Seq
		}
	}
	if iter.Error() != nil {
		s.suspect.Store(true)
	}
	return "", 0
}

func (e revEntry) settled(tip headers.TipRef, chain revocationHeaders) bool {
	if e.Dispute != nil || e.Overflow {
		return false
	}
	for _, binding := range e.Bindings {
		if tip.Height <= binding.Height || tip.Height-binding.Height <= revDepth {
			return false
		}
		if header, err := readRevocationHeader(chain, binding.Height, tip); err != nil || header == nil {
			return false
		}
	}
	return true
}

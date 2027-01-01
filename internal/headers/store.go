package headers

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/store"
	sdkchainhash "github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/syndtr/goleveldb/leveldb"
)

// ErrRangeExceedsTip is returned by RangeHeaders when the requested range
// extends past the chain tip observed under the read lock. The tip value
// returned alongside this error is authoritative for the snapshot.
var ErrRangeExceedsTip = errors.New("headers: range exceeds tip")

// ErrPrevHashMismatch is returned by AddHeaders when a header does not link to
// the current tip — the signal that our tip may be on a minority fork. The
// syncer catches this (errors.Is) and attempts ReorgTo instead of giving up.
// The wrapped message deliberately keeps the literal "prev hash mismatch"
// substring that `anvil doctor` and /status health checks match on.
var ErrPrevHashMismatch = errors.New("prev hash mismatch")

// maxReorgDepth bounds how far below the tip ReorgTo will roll back to adopt a
// competing chain. Real BSV reorgs are a handful of blocks; a day of headers is
// a generous ceiling that still stops a broken/hostile peer from forcing an
// unbounded rollback. A fork deeper than this is surfaced as an error for
// operator/doctor handling rather than auto-adopted.
const maxReorgDepth = 144

// Key prefixes for LevelDB.
var (
	prefixHeader = []byte("h:")   // h:<height_be> → serialized 80-byte header
	prefixHash   = []byte("hi:")  // hi:<hash> → height (4 bytes big-endian)
	prefixMerkle = []byte("m:")   // m:<height_be> → merkle root (32 bytes)
	keyTip       = []byte("tip")  // tip → height (4 bytes big-endian)
	keyWork      = []byte("work") // work → cumulative chain work (big.Int bytes)
)

// Store is a LevelDB-backed block header store that implements the go-sdk
// ChainTracker interface for sovereign SPV verification.
type Store struct {
	sidecarEvents atomic.Pointer[chainEventHooks]

	db          *leveldb.DB
	mu          sync.RWMutex
	chainWrites sync.RWMutex // acquired before mu by active-chain writers
	tip         uint32
	work        *big.Int    // cumulative work of the active chain
	skipPoW     bool        // skips only the hash-meets-target comparison; set only by NewTestStore
	rules       *chainRules // rulesFor(the store's network) outside tests (rules.go)
	diff        *difficultyObserver
	// observeRules keeps a header that breaks a header rule, counted as a
	// violation, instead of rejecting it (SetRulesEnforced, health.go).
	observeRules bool
	health       *healthMonitor
	// failHeaderRead is set only by tests: the error it returns for a height
	// fails readStoredHeader's read of that stored header (window.go), as
	// the rule window and the checkpoint check read it.
	failHeaderRead func(height uint32) error

	gen       chainGen
	tipFeed   *broadcaster[uint32]
	reorgFeed *broadcaster[ReorgNotice]
}

// NewStore opens or creates a mainnet header store at the given path.
// If the store is empty, it writes the genesis header at height 0.
func NewStore(path string) (*Store, error) { return openStore(path, mainnetRules()) }

// openStore is NewStore with the given network's rules.
func openStore(path string, rules *chainRules) (*Store, error) {
	db, err := store.OpenWithRecover(path, nil)
	if err != nil {
		return nil, fmt.Errorf("open header store: %w", err)
	}

	s := &Store{db: db, work: big.NewInt(0), rules: rules, diff: newDifficultyObserver(),
		health: newHealthMonitor(), tipFeed: newBroadcaster[uint32](), reorgFeed: newBroadcaster[ReorgNotice]()}

	// Load current tip
	tipBytes, err := db.Get(keyTip, nil)
	if err == leveldb.ErrNotFound {
		// Empty store — write genesis
		if err := s.writeGenesis(); err != nil {
			_ = db.Close()
			return nil, err
		}
	} else if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read tip: %w", err)
	} else {
		s.tip = binary.BigEndian.Uint32(tipBytes)
	}

	// Load cumulative work
	workBytes, err := db.Get(keyWork, nil)
	if err == nil {
		s.work.SetBytes(workBytes)
	} else if err != leveldb.ErrNotFound {
		_ = db.Close()
		return nil, fmt.Errorf("read work: %w", err)
	}

	// Compare the stored chain with the checkpoint now, so a store that
	// disagrees with it is logged as it opens. It is one read, and its
	// result never fails the open (health.go).
	s.CheckpointStatus()
	return s, nil
}

// NewTestStore creates a store for unit tests that use synthetic headers
// without real proof of work. It skips only the check that a header's hash
// meets its target; every other header rule (rules.go) still applies, so the
// synthetic headers must still claim a target within the proof-of-work limit.
func NewTestStore(path string) (*Store, error) {
	s, err := NewStore(path)
	if err != nil {
		return nil, err
	}
	s.skipPoW = true
	return s, nil
}

// Close closes the underlying LevelDB.
func (s *Store) Close() error {
	return s.db.Close()
}

// Tip returns the current chain tip height.
func (s *Store) Tip() uint32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tip
}

// SubscribeTip registers ch to receive the new tip height after every
// successful AddHeaders append or adopted ReorgTo. Non-blocking send: a slow
// or absent subscriber is skipped, never stalling header sync. Returns an
// unsubscribe function.
func (s *Store) SubscribeTip(ch chan uint32) func() { return s.tipFeed.subscribe(ch) }

// SubscribeReorg registers ch to receive a ReorgNotice each time ReorgTo
// adopts a competing chain. Same non-blocking-send contract as SubscribeTip.
func (s *Store) SubscribeReorg(ch chan ReorgNotice) func() { return s.reorgFeed.subscribe(ch) }

// AddHeaders stores a batch of sequential headers starting at the given height.
// Validates:
//   - Prev-hash linkage against the existing chain tip
//   - The header rules (rules.go): proof of work within the network's
//     proof-of-work limit, the checkpoint, and the difficulty floor
//   - Tracks cumulative chain work
//
// The batch is stored whole or not at all. Once it is stored, the
// observe-only difficulty check (observe.go) counts any header whose bits
// differ from the exact difficulty algorithm; that check never rejects. In
// observe mode (SetRulesEnforced(false)) a header that breaks a rule is kept
// and counted as a violation (health.go).
func (s *Store) AddHeaders(startHeight uint32, headers []*wire.BlockHeader) error {
	// Registered before the unlock, so it runs after it: what the rule check
	// found is logged, and logging never happens under the store lock.
	var rc *ruleCheck
	defer func() { s.finishRuleCheck(rc) }()

	s.chainWrites.Lock()
	defer s.chainWrites.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	if startHeight != s.tip+1 {
		return fmt.Errorf("expected start height %d, got %d", s.tip+1, startHeight)
	}

	if len(headers) == 0 {
		return nil
	}

	tipHash, err := s.hashAtHeight(s.tip)
	if err != nil {
		return fmt.Errorf("get tip hash: %w", err)
	}
	rc = s.newRuleCheck(startHeight, len(headers), *tipHash)

	batch := new(leveldb.Batch)
	height := startHeight
	batchWork := new(big.Int)

	for i, hdr := range headers {
		// Check prev-hash linkage
		if hdr.PrevBlock != *tipHash {
			if i == 0 {
				return fmt.Errorf("header %d at height %d: %w", i, height, ErrPrevHashMismatch)
			}
			return fmt.Errorf("header %d at height %d: batch linkage mismatch", i, height)
		}

		// Apply the header rules
		if err := rc.check(hdr); err != nil {
			return fmt.Errorf("header %d at height %d: %w", i, height, err)
		}

		// Serialize header
		var buf bytes.Buffer
		if err := hdr.Serialize(&buf); err != nil {
			return fmt.Errorf("serialize header %d: %w", i, err)
		}

		blockHash := hdr.BlockHash()
		heightKey := heightToKey(prefixHeader, height)
		hashKey := append(append([]byte{}, prefixHash...), blockHash[:]...)
		merkleKey := heightToKey(prefixMerkle, height)
		heightBytes := make([]byte, 4)
		binary.BigEndian.PutUint32(heightBytes, height)

		batch.Put(heightKey, buf.Bytes())
		batch.Put(hashKey, heightBytes)
		batch.Put(merkleKey, hdr.MerkleRoot[:])

		batchWork.Add(batchWork, WorkForHeader(hdr))

		tipHash = &blockHash
		height++
	}

	// Update tip and cumulative work
	newTip := height - 1
	tipBytes := make([]byte, 4)
	binary.BigEndian.PutUint32(tipBytes, newTip)
	batch.Put(keyTip, tipBytes)

	newWork := new(big.Int).Add(s.work, batchWork)
	batch.Put(keyWork, newWork.Bytes())

	if err := s.db.Write(batch, nil); err != nil {
		return fmt.Errorf("write batch: %w", err)
	}

	s.tip = newTip
	s.work = newWork
	rc.committed = true
	s.tipFeed.publish(newTip)
	if events := s.sidecarEvents.Load(); events != nil {
		events.tip(newTip, tipHash)
	}
	return nil
}

// Work returns the cumulative chain work.
func (s *Store) Work() *big.Int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return new(big.Int).Set(s.work)
}

// HeaderAtHeight returns the raw 80-byte header at the given height.
func (s *Store) HeaderAtHeight(height uint32) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.db.Get(heightToKey(prefixHeader, height), nil)
}

// RangeHeaders returns N consecutive raw 80-byte headers starting at `from`,
// along with the chain tip observed at the start of the read. The full range
// is read under a single RLock so a concurrent Rollback cannot interleave
// headers from different chain states into the response.
func (s *Store) RangeHeaders(from, count uint32) ([][]byte, uint32, error) {
	if count == 0 {
		return nil, 0, fmt.Errorf("count must be >= 1")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	tip := s.tip
	last := uint64(from) + uint64(count) - 1
	if last > uint64(tip) {
		return nil, tip, ErrRangeExceedsTip
	}
	out, err := s.readHeadersLocked(from, count)
	if err != nil {
		return nil, tip, err
	}
	return out, tip, nil
}

// RangeHeadersTruncated is RangeHeaders without the hard tip-exceeded
// error: count is clamped to what exists from `from` up to tip (zero past
// tip), matching go-chaintracks' collectHeaders (routes/fiber/routes.go
// :458-469), which stops at the first missing height and still answers
// 200. Chaintracks v2 /headers(.bin) only (handlers_chaintracks_v2.go) —
// native /headers/range keeps RangeHeaders' hard-error contract as-is.
func (s *Store) RangeHeadersTruncated(from, count uint32) ([][]byte, uint32, error) {
	if count == 0 {
		return nil, 0, fmt.Errorf("count must be >= 1")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	tip := s.tip
	if from > tip {
		return nil, tip, nil
	}
	available := uint64(tip) - uint64(from) + 1
	if uint64(count) > available {
		count = uint32(available) //nolint:gosec // available < count (a uint32) in this branch
	}
	out, err := s.readHeadersLocked(from, count)
	if err != nil {
		return nil, tip, err
	}
	return out, tip, nil
}

// readHeadersLocked reads count consecutive headers from `from`; the caller
// must hold s.mu and have already bounds-checked count.
func (s *Store) readHeadersLocked(from, count uint32) ([][]byte, error) {
	out := make([][]byte, 0, count)
	// Iterate by offset so the loop counter cannot overflow uint32 even when
	// from+count would wrap.
	for i := uint32(0); i < count; i++ {
		h := from + i
		raw, err := s.db.Get(heightToKey(prefixHeader, h), nil)
		if err != nil {
			return nil, fmt.Errorf("header at %d: %w", h, err)
		}
		if len(raw) != 80 {
			return nil, fmt.Errorf("header at %d: expected 80 bytes, got %d", h, len(raw))
		}
		out = append(out, raw)
	}
	return out, nil
}

// --- ChainTracker interface (go-sdk) ---

// IsValidRootForHeight checks if the given merkle root matches the header at
// the given height. This is the core SPV verification primitive.
func (s *Store) IsValidRootForHeight(_ context.Context, root *sdkchainhash.Hash, height uint32) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.validRootLocked(root, height)
}

func (s *Store) validRootLocked(root *sdkchainhash.Hash, height uint32) (bool, error) {
	merkle, err := s.db.Get(heightToKey(prefixMerkle, height), nil)
	if err == leveldb.ErrNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return bytes.Equal(merkle, root[:]), nil
}

// PinRootAtDepth pins a root and tip through a wallet write. Header reads can
// continue while the pin is held. The caller must release a successful pin.
func (s *Store) PinRootAtDepth(ctx context.Context, root *sdkchainhash.Hash, height, minimum uint32) func() {
	s.chainWrites.RLock()
	s.mu.RLock()
	valid, err := s.validRootLocked(root, height)
	pinned := ctx.Err() == nil && err == nil && valid && height > 0 && height <= s.tip && s.tip-height+1 >= minimum
	s.mu.RUnlock()
	if !pinned {
		s.chainWrites.RUnlock()
		return nil
	}
	return s.chainWrites.RUnlock
}

// CurrentHeight returns the chain tip height.
func (s *Store) CurrentHeight(_ context.Context) (uint32, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tip, nil
}

// --- helpers ---

func heightToKey(prefix []byte, height uint32) []byte {
	key := make([]byte, len(prefix)+4)
	copy(key, prefix)
	binary.BigEndian.PutUint32(key[len(prefix):], height)
	return key
}

type chainEventHooks struct {
	tip   func(uint32, fmt.Stringer)
	reorg func(uint32, fmt.Stringer, int)
}

func (s *Store) SetSidecarEvents(tip func(uint32, fmt.Stringer), reorg func(uint32, fmt.Stringer, int)) {
	s.sidecarEvents.Store(&chainEventHooks{tip: tip, reorg: reorg})
}

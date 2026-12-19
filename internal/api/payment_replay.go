package api

import (
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

// Replay protection for payments. An X-Bsv-Payment is not bound to a
// challenge, so without it one transaction would pay for any number of
// requests. BRC-121 section 5 step 5 refuses a replayed payment with 402
// (0121.md:97). The gate remembers the txid of every payment it accepts, on
// either payment path, in one set, and refuses that txid again on either path
// with ERR_PAYMENT_REPLAYED: a transaction accepted as a BRC-121 payment
// cannot pay again as an X-Bsv-Payment, or the other way round.
//
// The runtime memory is bounded: at most directPaymentReplayCapacity txids are
// kept, and an accepted payment is never evicted to admit another one. An entry
// is forgotten after 24 hours only once the node tip has advanced 290 blocks
// from its acceptance tip. An unknown-tip entry, or one held while headers
// stall, remains until the 14-day hard ceiling (the node's default mempool
// expiry). The fenced residue is a payment that stays unmined for more than
// 145 blocks after acceptance: once its entry is forgotten, which can be at
// the 290-block point, it is not yet 144 blocks deep and can pay once more.
// Measured full (TestDirectPaymentReplaySetMemory): 11.6 MB (11.1 MiB) of heap;
// the fixed capacity keeps this bounded even though each entry includes a tip.
// Direct-payment entries are also kept in one fixed-record file under the node
// data directory. BRC-121 entries are not written there: the node wallet is
// their durable record, and both paths share this set only while the node runs.
const (
	directPaymentReplayWindow   = 24 * time.Hour
	directPaymentReplayCeiling  = 14 * 24 * time.Hour
	directPaymentReplayCapacity = 100_000
	directPaymentReplayBlocks   = 2 * (maxDirectPaymentDepth + 1) // 290
)

// errPaymentReplayed refuses a payment whose transaction, txid, already paid
// for a request on either payment path, or is being verified for another
// request right now.
func errPaymentReplayed(txid string) error {
	return &paymentRefusal{code: codePaymentReplayed,
		msg: "payment transaction " + txid + " was already used: one transaction pays for one request"}
}

var errPaymentReplayFull = &paymentRefusal{
	code:       codePaymentReplayFull,
	msg:        "payment replay protection is full; retry the same transaction after capacity expires",
	retryAfter: time.Minute,
}

const paymentReplayUnavailableMessage = "payment replay protection is unavailable; retry the same transaction later"

var errPaymentReplayUnavailable = &paymentRefusal{
	code:       codePaymentReplayFull,
	msg:        paymentReplayUnavailableMessage,
	retryAfter: time.Minute,
}

// replayEntry is one accepted payment txid and when it was accepted, as the
// time since the set was made (monotonic, and 8 bytes rather than 24).
type replayEntry struct {
	txid      chainhash.Hash
	at        time.Duration
	tip       uint32
	acceptSeq uint64
	direct    bool
}

// paymentReplaySet holds the txids of accepted payments, and the txids
// being verified right now, so that two requests carrying the same payment at
// once cannot both pass.
type paymentReplaySet struct {
	mu            sync.Mutex
	now           func() time.Time
	headerTip     func() uint32
	base          time.Time // when the set was made
	window        time.Duration
	hardCeiling   time.Duration
	capacity      int
	accepted      map[chainhash.Hash]struct{}
	inFlight      map[chainhash.Hash]struct{}
	cleaning      map[chainhash.Hash]struct{}
	ring          []replayEntry // accepted txids in acceptance order, oldest at head
	head          int
	size          int
	overflowUntil time.Duration // fail closed if a damaged store held over capacity
	nextExpiry    time.Duration
	lastTip       uint32
	directVersion uint64
	directAccept  uint64
	directRemoval uint64
}

type paymentReplayClaim uint8

func (s *paymentReplaySet) ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	return s.now().Sub(s.base) >= s.overflowUntil && s.size+len(s.inFlight) < s.capacity
}

func (s *paymentReplaySet) isInFlight(txid chainhash.Hash) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inFlightLocked(txid)
}

func (s *paymentReplaySet) inFlightLocked(txid chainhash.Hash) bool {
	_, verifying := s.inFlight[txid]
	_, cleaning := s.cleaning[txid]
	return verifying || cleaning
}

// An expired journal entry needs exclusive access, but its removal never
// records an acceptance and does not need a slot for one.
func (s *paymentReplaySet) beginCleanup(txid chainhash.Hash) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlightLocked(txid) {
		return false
	}
	s.cleaning[txid] = struct{}{}
	return true
}

func (s *paymentReplaySet) endCleanup(txid chainhash.Hash) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cleaning, txid)
}

const (
	replayClaimed paymentReplayClaim = iota
	replayAccepted
	replayInFlight
	replayFull
	replayUnavailable
)

// newPaymentReplaySet returns a set that remembers txids for window, and at
// most capacity of them, which is at least 1: a set that could hold none
// would have nothing to evict when it is full.
func newPaymentReplaySet(window time.Duration, capacity int, now func() time.Time, headerTip ...func() uint32) *paymentReplaySet {
	s := &paymentReplaySet{
		now:         now,
		base:        now(),
		window:      window,
		hardCeiling: directPaymentReplayCeiling,
		capacity:    max(capacity, 1),
		accepted:    make(map[chainhash.Hash]struct{}),
		inFlight:    make(map[chainhash.Hash]struct{}),
		cleaning:    make(map[chainhash.Hash]struct{}),
		nextExpiry:  time.Duration(1<<63 - 1),
	}
	if len(headerTip) > 0 {
		s.headerTip = headerTip[0]
	}
	return s
}

// begin claims txid for one verification. It returns false when txid was
// accepted within the window, or when another request is verifying it now.
// Every true return must be followed by end.
func (s *paymentReplaySet) begin(txid chainhash.Hash) bool {
	return s.claim(txid) == replayClaimed
}

// claim distinguishes a payment already served from one another request is
// still checking. Callers that take a claim must release it with end.
func (s *paymentReplaySet) claim(txid chainhash.Hash) paymentReplayClaim {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	if _, ok := s.accepted[txid]; ok {
		return replayAccepted
	}
	if s.inFlightLocked(txid) {
		return replayInFlight
	}
	if s.now().Sub(s.base) < s.overflowUntil {
		return replayFull
	}
	// Reserve capacity for every verification in flight. If they all pass,
	// end can remember every one without evicting an earlier acceptance.
	if s.size+len(s.inFlight) >= s.capacity {
		return replayFull
	}
	s.inFlight[txid] = struct{}{}
	return replayClaimed
}

// end releases begin's claim. An accepted payment's txid is remembered; a
// refused one's is forgotten, so the payer can retry it, for example after ARC
// was unreachable.
func (s *paymentReplaySet) end(txid chainhash.Hash, accepted bool) {
	s.endAt(txid, accepted, s.now())
}

func (s *paymentReplaySet) endAt(txid chainhash.Hash, accepted bool, acceptedAt time.Time) {
	s.endRecord(txid, accepted, acceptedAt, s.currentTip(), false)
}

func (s *paymentReplaySet) endDirectAt(txid chainhash.Hash, accepted bool, acceptedAt time.Time, tip uint32) {
	s.endRecord(txid, accepted, acceptedAt, tip, true)
}

func (s *paymentReplaySet) endRecord(txid chainhash.Hash, accepted bool, acceptedAt time.Time, tip uint32, direct bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inFlight, txid)
	if !accepted {
		return
	}
	s.expire()
	e := replayEntry{txid: txid, at: acceptedAt.Sub(s.base), tip: tip, direct: direct}
	if direct {
		s.directAccept++
		s.directVersion++
		e.acceptSeq = s.directAccept
	}
	s.push(e)
	s.accepted[txid] = struct{}{}
}

// restore loads accepted records in acceptance order before the gate serves.
// If a damaged or externally modified store exceeds the fixed capacity, the
// set holds the oldest capacity and refuses every unknown txid until even the
// newest omitted record has expired.
func (s *paymentReplaySet) restore(records []persistedPaymentReplay) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().Sub(s.base)
	tip := s.currentTip()
	for _, record := range records {
		if _, exists := s.accepted[record.txid]; exists {
			continue
		}
		at := record.acceptedAt.Sub(s.base)
		if now >= at+s.hardCeiling || (now >= at+s.window && tip > 0 && record.headerTip > 0 && uint64(tip) >= uint64(record.headerTip)+directPaymentReplayBlocks) {
			continue
		}
		// Entries already in the set (a BRC-121 payment accepted while the
		// durable record was unavailable) count against capacity too.
		if s.size >= s.capacity {
			until := at + s.hardCeiling
			if until > s.overflowUntil {
				s.overflowUntil = until
			}
			continue
		}
		s.directAccept++
		s.directVersion++
		s.push(replayEntry{txid: record.txid, at: at, tip: record.headerTip, direct: true, acceptSeq: s.directAccept})
		s.accepted[record.txid] = struct{}{}
	}
}

// expire compacts the ring only when time or the header tip can change an
// answer. That keeps ordinary claims O(1) between blocks and expiry boundaries.
func (s *paymentReplaySet) expire() {
	now := s.now().Sub(s.base)
	tip := s.currentTip()
	if now < s.nextExpiry && tip == s.lastTip {
		return
	}
	next := time.Duration(1<<63 - 1)
	kept := make([]replayEntry, 0, s.size)
	for i := 0; i < s.size; i++ {
		e := s.ring[(s.head+i)%len(s.ring)]
		hardAt := e.at + s.hardCeiling
		normalAt := e.at + s.window
		expired := now >= hardAt || (now >= normalAt && tip > 0 && e.tip > 0 && uint64(tip) >= uint64(e.tip)+directPaymentReplayBlocks)
		if expired {
			delete(s.accepted, e.txid)
			if e.direct {
				s.directRemoval++
				s.directVersion++
			}
			continue
		}
		kept = append(kept, e)
		checkAt := hardAt
		if tip > 0 && e.tip > 0 && uint64(tip) >= uint64(e.tip)+directPaymentReplayBlocks {
			checkAt = normalAt
		}
		if checkAt < next {
			next = checkAt
		}
	}
	clear(s.ring)
	copy(s.ring, kept)
	s.head, s.size, s.nextExpiry, s.lastTip = 0, len(kept), next, tip
}

// push appends e at the tail, growing the ring up to capacity entries. The
// caller makes room first, so a ring at capacity is never full here.
func (s *paymentReplaySet) push(e replayEntry) {
	if s.size == len(s.ring) {
		n := min(max(2*len(s.ring), 64), s.capacity)
		grown := make([]replayEntry, n)
		for i := 0; i < s.size; i++ {
			grown[i] = s.ring[(s.head+i)%len(s.ring)]
		}
		s.ring, s.head = grown, 0
	}
	s.ring[(s.head+s.size)%len(s.ring)] = e
	s.size++
	checkAt := e.at + s.hardCeiling
	if checkAt < s.nextExpiry {
		s.nextExpiry = checkAt
	}
}

func (s *paymentReplaySet) currentTip() uint32 {
	if s.headerTip == nil {
		return 0
	}
	return s.headerTip()
}

type paymentReplaySnapshot struct {
	records        []persistedPaymentReplay
	version        uint64
	acceptSeq      uint64
	removalVersion uint64
}

func (s *paymentReplaySet) snapshotDirect(after uint64) paymentReplaySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	snapshot := paymentReplaySnapshot{version: s.directVersion, acceptSeq: s.directAccept, removalVersion: s.directRemoval}
	for i := 0; i < s.size; i++ {
		e := s.ring[(s.head+i)%len(s.ring)]
		if e.direct && e.acceptSeq > after {
			snapshot.records = append(snapshot.records, persistedPaymentReplay{
				txid: e.txid, acceptedAt: s.base.Add(e.at), headerTip: e.tip,
			})
		}
	}
	return snapshot
}

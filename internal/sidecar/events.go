package sidecar

import (
	"encoding/json"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
)

type eventFamily uint8

const (
	envelopeStored eventFamily = iota
	messageReceived
	watchTx
	overlayAdmitted
	paymentReceived
	chainTip
	chainReorg
	overlaySpent
	storageStored
	storageRenewed
	storageExpired
	familyCount
)

var familyNames = [familyCount]string{
	"envelope.stored", "message.received", "watch.tx", "overlay.admitted",
	"payment.received", "chain.tip", "chain.reorg",
	"overlay.spent", "storage.stored", "storage.renewed", "storage.expired",
}

func parseFamily(name string) (eventFamily, bool) {
	for family, candidate := range familyNames {
		if name == candidate {
			return eventFamily(family), true
		}
	}
	return 0, false
}

const (
	eventQueueCapacity = 10000
	eventMaxCount      = 1000000
	eventMaxAge        = 7 * 24 * time.Hour
	eventScanLimit     = 10000 // stored events one read may scan
	eventBatchLimit    = 256   // queued events one write may take
)

type Event struct {
	Seq    uint64          `json:"seq"`
	Time   int64           `json:"time"` // Unix seconds.
	Family string          `json:"family"`
	Data   json.RawMessage `json:"data"`
}

type pendingEvent struct {
	sub  *eventSubscription
	data any
}

type eventSubscription struct {
	family  eventFamily
	queue   chan pendingEvent
	mu      sync.Mutex
	retired bool
}

type subscriptions [familyCount]*eventSubscription

// Journal records an operator's node events. The source path only checks its
// subscription and attempts a nonblocking enqueue of the redacted fields.
//
// With no side-car granting an event family nothing runs: no worker, no open
// database, no goroutine, even if an old journal directory exists. A grant
// starts the worker, and the worker opens an existing journal itself, so boot
// never waits on journal I/O.
//
// The moment the last grant goes away (a set, a removal or a reload) the
// worker stops and the database is closed once in-flight reads finish.
//
// Dropped events: a full writer queue, a failed write, or a discard because
// the subscription was replaced or removed since enqueue drops events and
// counts them, as does skipping an unreadable record. Every read page
// carries "dropped", the count since this daemon
// started: it resets to zero on restart, so a side-car compares it between
// reads of one daemon run and treats a lower value as a restart. A side-car
// that sees it grow between reads knows it missed events.
type Journal struct {
	path      string
	logger    *slog.Logger
	now       func() time.Time
	limit     uint64
	maxAge    time.Duration // longest an event is kept
	queueCap  int           // events that may wait for the writer
	scanLimit int           // stored events one read may scan
	tick      time.Duration // maintenance interval
	openDB    func(path string, now time.Time, limit uint64) (*eventDB, error)

	active atomic.Pointer[subscriptions]

	mu        sync.Mutex
	queue     chan pendingEvent // active grants, possibly awaiting worker handoff
	worker    *eventWorker
	closing   *subscriptions // grants that may still drain on an open DB during Close
	changed   chan struct{}
	db        *eventDB
	opening   bool
	fault     bool
	closed    bool
	closeWait time.Duration // longest Close waits for worker cleanup
	shut      chan struct{} // closed by close; ends long polls
	readers   sync.WaitGroup

	starts   atomic.Int64 // workers started, for tests that must see a transient one
	dropped  *counters.Counter
	droppedN atomic.Uint64
}

func newJournal(dataDir string, logger *slog.Logger) *Journal {
	return &Journal{
		path: filepath.Join(dataDir, "sidecar-events"), logger: logger,
		now: time.Now, limit: eventMaxCount, maxAge: eventMaxAge, queueCap: eventQueueCapacity, scanLimit: eventScanLimit, tick: time.Minute,
		closeWait: 2 * time.Second, openDB: openEventDB, changed: make(chan struct{}), shut: make(chan struct{}),
	}
}

func (j *Journal) subscribe(entries []Entry) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return
	}
	var next subscriptions
	old := j.active.Load()
	for _, entry := range entries {
		for _, name := range entry.Events {
			family, _ := parseFamily(name) // Registry snapshots are validated.
			if next[family] != nil {
				continue
			}
			if j.queue == nil {
				j.queue = make(chan pendingEvent, j.queueCap)
				j.opening = true
			}
			if old != nil {
				next[family] = old[family]
			}
			if next[family] == nil {
				next[family] = &eventSubscription{family: family, queue: j.queue}
			}
		}
	}
	j.retireLocked(old, &next)
	if next == (subscriptions{}) {
		j.active.Store(nil)
		j.stopLocked()
		return
	}
	j.startLocked()
	j.active.Store(&next)
}

// Retire before stopping a queue, so any enqueue that wins the race with
// retirement is visible to the final drain.
func (j *Journal) retireLocked(old, next *subscriptions) {
	if old == nil {
		return
	}
	for family, sub := range old {
		if sub != nil && (next == nil || next[family] != sub) {
			sub.mu.Lock()
			sub.retired = true
			sub.mu.Unlock()
		}
	}
}

func (j *Journal) subscription(family eventFamily) *eventSubscription {
	if j != nil {
		if active := j.active.Load(); active != nil {
			return active[family]
		}
	}
	return nil
}

func (j *Journal) enqueue(sub *eventSubscription, data any) {
	sub.mu.Lock()
	if !sub.retired {
		select {
		case sub.queue <- pendingEvent{sub: sub, data: data}:
			sub.mu.Unlock()
			return
		default:
		}
	}
	sub.mu.Unlock()
	j.noteDropped(1)
}

func (j *Journal) noteDropped(n int) uint64 {
	if n == 0 {
		return j.droppedN.Load()
	}
	total := j.droppedN.Add(uint64(n))
	if j.dropped != nil {
		j.dropped.Add(uint64(n))
	}
	return total
}

func (j *Journal) signalLocked() {
	close(j.changed)
	j.changed = make(chan struct{})
}

package sidecar

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
)

// The worker keeps its queue and DB until it has finished cleanup. A grant
// arriving during cleanup can prepare a queue but cannot start a worker.
type eventWorker struct {
	journal *Journal
	queue   chan pendingEvent
	stop    chan struct{}
	done    chan struct{}
	db      *eventDB
}

func (j *Journal) startLocked() {
	if j.worker != nil || j.queue == nil {
		return
	}
	if j.dropped == nil {
		j.dropped = counters.Register(counters.Spec{
			Name: "sidecar_events_dropped", Help: "sidecar events dropped by the journal",
		})
	}
	w := &eventWorker{journal: j, queue: j.queue, stop: make(chan struct{}), done: make(chan struct{})}
	j.worker = w
	j.starts.Add(1)
	go w.run()
}

func (j *Journal) stopLocked() {
	if j.queue == nil {
		return
	}
	if j.worker != nil && j.worker.queue == j.queue {
		close(j.worker.stop)
	} else {
		// This queue was retired before it ever had a worker.
		j.noteDropped(len(j.queue))
	}
	j.queue = nil
	j.opening = false
	j.signalLocked()
}

func (w *eventWorker) stopped() bool {
	select {
	case <-w.stop:
		return true
	default:
		return false
	}
}

func (w *eventWorker) run() {
	j := w.journal
	defer w.finish()
	w.open(false)
	j.mu.Lock()
	if w.stopped() {
		j.mu.Unlock()
		return
	}
	ticker := time.NewTicker(j.tick)
	j.mu.Unlock()
	defer ticker.Stop()
	for !w.stopped() {
		select {
		case event := <-w.queue:
			batch := []pendingEvent{event}
			for len(batch) < eventBatchLimit {
				select {
				case more := <-w.queue:
					batch = append(batch, more)
					continue
				default:
				}
				break
			}
			w.flush(batch)
		case <-ticker.C:
			w.maintain()
		case <-w.stop:
			return
		}
	}
}

func (w *eventWorker) finish() {
	j := w.journal
	// Retirement has barred new sends before signaling stop.
	rest := make([]pendingEvent, 0, len(w.queue))
	for len(w.queue) > 0 {
		rest = append(rest, <-w.queue)
	}
	w.flush(rest)

	j.mu.Lock()
	j.db = nil // Prevent any new pins before waiting for existing readers.
	j.mu.Unlock()
	j.readers.Wait()
	if w.db != nil {
		j.report(w.db.Close(), false)
	}

	j.mu.Lock()
	close(w.done)
	j.worker = nil
	j.startLocked()
	j.mu.Unlock()
}

// close retires grants and gives the worker a bounded window to drain to an
// already open database. The worker owns cleanup even after that wait expires.
func (j *Journal) close() {
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return
	}
	j.closed = true
	close(j.shut)
	active := j.active.Swap(nil)
	j.retireLocked(active, nil)
	worker := j.worker
	if worker != nil && worker.queue == j.queue {
		j.closing = active
	}
	j.stopLocked()
	j.mu.Unlock()

	if worker != nil {
		timer := time.NewTimer(j.closeWait)
		defer timer.Stop()
		select {
		case <-worker.done:
		case <-timer.C:
		}
		j.mu.Lock()
		j.closing = nil
		j.mu.Unlock()
	}
}

func (j *Journal) report(err error, changed bool) {
	j.mu.Lock()
	warn := err != nil && !j.fault
	j.fault = err != nil
	if changed {
		j.signalLocked()
	}
	j.mu.Unlock()
	if warn {
		j.warnFault()
	}
}

func (j *Journal) warnFault() {
	j.logger.Warn("sidecar event journal unavailable", "code", "ERR_SIDECAR_JOURNAL")
}

func (w *eventWorker) open(create bool) {
	j := w.journal
	j.mu.Lock()
	if w.stopped() {
		j.mu.Unlock()
		return
	}
	j.opening = true
	now, limit := j.now, j.limit
	j.mu.Unlock()

	db, err := w.openPath(create, now(), limit)
	j.mu.Lock()
	if w.stopped() {
		j.mu.Unlock()
		if db != nil {
			_ = db.Close()
		}
		return
	}
	w.db, j.db = db, db
	j.opening = false
	warn := err != nil && !j.fault
	j.fault = err != nil
	j.signalLocked()
	j.mu.Unlock()
	if warn {
		j.warnFault()
	}
}

// openPath checks for stop between filesystem operations. An open already in
// progress may finish after stop; open closes its result without publishing it.
func (w *eventWorker) openPath(create bool, now time.Time, limit uint64) (*eventDB, error) {
	j := w.journal
	if w.stopped() {
		return nil, nil
	}
	if create {
		if err := os.Mkdir(j.path, 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
	}
	info, err := os.Lstat(j.path)
	if !create && os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errSidecarFile
	}
	if w.stopped() {
		return nil, nil
	}
	db, err := w.openAndPrune(now, limit)
	if !errors.Is(err, errJournalUnreadable) || w.stopped() {
		return db, err
	}
	aside := j.path + ".corrupt-" + strconv.FormatInt(now.UnixNano(), 10)
	if err := os.Rename(j.path, aside); err != nil {
		return nil, err
	}
	j.logger.Warn("sidecar event journal reset", "code", "ERR_SIDECAR_JOURNAL_RESET")
	w.cleanBackups(aside)
	if w.stopped() {
		return nil, nil
	}
	if err := os.Mkdir(j.path, 0700); err != nil {
		return nil, err
	}
	if w.stopped() {
		return nil, nil
	}
	return w.openAndPrune(now, limit)
}

func (w *eventWorker) openAndPrune(now time.Time, limit uint64) (*eventDB, error) {
	j := w.journal
	db, err := j.openDB(j.path, now, limit)
	if err != nil || db == nil || w.stopped() {
		return db, err
	}
	j.mu.Lock()
	maxAge := j.maxAge
	j.mu.Unlock()
	if err := db.prune(now, limit, maxAge); err != nil {
		_ = db.Close()
		if isCorruption(err) {
			err = errJournalUnreadable
		}
		return nil, err
	}
	w.noteSkipped(db)
	return db, nil
}

func (w *eventWorker) cleanBackups(aside string) {
	if w.stopped() {
		return
	}
	parent, base := filepath.Split(w.journal.path)
	entries, _ := os.ReadDir(parent)
	for _, entry := range entries {
		suffix, match := strings.CutPrefix(entry.Name(), base+".corrupt-")
		stamp, err := strconv.ParseInt(suffix, 10, 64)
		if !match || err != nil || suffix != strconv.FormatInt(stamp, 10) || !entry.IsDir() {
			continue
		}
		path := filepath.Join(parent, entry.Name())
		if w.stopped() {
			return
		}
		if path != aside {
			_ = os.RemoveAll(path)
		}
	}
}

func (w *eventWorker) maintain() {
	j := w.journal
	j.mu.Lock()
	fault, now, limit, maxAge := j.fault, j.now, j.limit, j.maxAge
	j.mu.Unlock()
	if w.stopped() {
		return
	}
	if w.db == nil {
		if fault {
			w.open(false)
		}
		return
	}
	oldest := w.db.oldest
	at := now()
	if w.stopped() {
		return
	}
	err := w.db.prune(at, limit, maxAge)
	w.noteSkipped(w.db)
	j.report(err, oldest != w.db.oldest)
}

func (w *eventWorker) batchGrants() *subscriptions {
	j := w.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	if w.queue == j.queue {
		return j.active.Load()
	}
	if w.db != nil {
		return j.closing
	}
	return nil
}

// flush filters revoked grants both before a possible lazy open and after
// encoding, before admitting the batch to the DB. A committed batch may
// finish while a grant change or Close is in progress.
func (w *eventWorker) flush(events []pendingEvent) {
	if len(events) == 0 {
		return
	}
	j := w.journal
	total, written := len(events), 0
	var err error
	defer func() {
		j.noteDropped(total - written)
		if err != nil || written > 0 {
			j.report(err, written > 0)
		}
	}()
	grants := w.batchGrants()
	if grants == nil {
		return
	}
	valid := events[:0]
	for _, p := range events {
		if grants[p.sub.family] == p.sub {
			valid = append(valid, p)
		}
	}
	if len(valid) == 0 {
		return
	}
	if w.db == nil {
		w.open(true)
		if w.db == nil {
			return
		}
	}

	encoded := make([]encodedEvent, 0, len(valid))
	for _, p := range valid {
		var data []byte
		data, err = json.Marshal(p.data)
		if err != nil {
			return
		}
		encoded = append(encoded, encodedEvent{sub: p.sub, data: data})
	}
	j.mu.Lock()
	now, limit := j.now, j.limit
	j.mu.Unlock()
	at := now()
	grants = w.batchGrants()
	if grants == nil {
		return
	}
	batch := encoded[:0]
	for _, p := range encoded {
		if grants[p.sub.family] == p.sub {
			batch = append(batch, p)
		}
	}
	if len(batch) == 0 {
		return
	}
	err = w.db.append(at, limit, batch)
	if err == nil {
		written = len(batch)
	}
}

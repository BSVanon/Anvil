package counters

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	anvilstore "github.com/BSVanon/Anvil/internal/store"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// FlushInterval is the most often the set is written to disk.
const FlushInterval = time.Minute

// flushInterval is FlushInterval; a test shortens it.
var flushInterval = FlushInterval

// Keys: "t:<name>" is a lifetime total; "h:<hour>:<name>" is one hourly
// bucket (hour is the unix hour, zero-padded so keys sort by time). Values
// are 8-byte big-endian.
const (
	totalPrefix = "t:"
	hourPrefix  = "h:"
)

type persister struct {
	db          *leveldb.DB
	flushedHour int64
	stop        chan struct{}
	done        chan struct{}
	once        sync.Once
	started     bool
}

func hourKey(h int64, name string) []byte {
	return []byte(fmt.Sprintf("%s%012d:%s", hourPrefix, h, name))
}

func u64(v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return b[:]
}

// Open opens the counter database in dir (the node's data dir) and merges
// what it holds into the registry. Anything counted before Open is kept.
// Call Start to begin the periodic flush, and Close at a clean stop.
func (r *Registry) Open(dir string) error {
	db, err := anvilstore.OpenWithRecover(filepath.Join(dir, "counters"), nil)
	if err != nil {
		return fmt.Errorf("open counters: %w", err)
	}
	r.current()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.persist != nil {
		_ = db.Close()
		return fmt.Errorf("counters already open")
	}
	if r.hydrated {
		r.persist = &persister{db: db, flushedHour: -1, stop: make(chan struct{}), done: make(chan struct{})}
		return nil
	}
	r.hydrated = true
	loaded := map[string]*stored{}
	get := func(name string) *stored {
		s := loaded[name]
		if s == nil {
			s = &stored{hours: map[int64]uint64{}}
			loaded[name] = s
		}
		return s
	}
	cur := r.curHour.Load()
	it := db.NewIterator(util.BytesPrefix([]byte(totalPrefix)), nil)
	for it.Next() {
		if len(it.Value()) == 8 {
			get(string(it.Key()[len(totalPrefix):])).total = binary.BigEndian.Uint64(it.Value())
		}
	}
	it.Release()
	it = db.NewIterator(util.BytesPrefix([]byte(hourPrefix)), nil)
	for it.Next() {
		key := string(it.Key()[len(hourPrefix):])
		hs, name, ok := strings.Cut(key, ":")
		h, err := strconv.ParseInt(hs, 10, 64)
		if !ok || err != nil || len(it.Value()) != 8 {
			continue
		}
		get(name).hours[h] = binary.BigEndian.Uint64(it.Value())
	}
	it.Release()
	for name, s := range loaded {
		if c, ok := r.families[name]; ok {
			c.absorb(s.total, s.hours, cur)
		} else {
			r.pending[name] = s
		}
	}
	// Earnings families that were stored come back as registered families,
	// so the operator view shows them before the first new payment, and the
	// bound on methods holds across restarts.
	for name := range loaded {
		if method, ok := earningMethod(name); ok {
			r.registerLocked(Spec{Name: name, Help: "sats earned through payment method " + method})
		}
	}
	r.methods = 0
	for name := range r.families {
		if method, ok := earningMethod(name); ok && method != otherMethod {
			r.methods++
		}
	}
	r.persist = &persister{db: db, flushedHour: -1, stop: make(chan struct{}), done: make(chan struct{})}
	return nil
}

// Start flushes every FlushInterval until ctx ends or Close is called.
func (r *Registry) Start(ctx context.Context) {
	r.mu.Lock()
	p := r.persist
	if p == nil || p.started {
		r.mu.Unlock()
		return
	}
	p.started = true
	r.mu.Unlock()
	go func() {
		defer close(p.done)
		t := time.NewTicker(flushInterval)
		defer t.Stop()
		failing := false
		for {
			select {
			case <-t.C:
				// One log line per failure streak, not one a minute.
				if err := r.Flush(); err != nil && !failing {
					slog.Warn("traffic counters are not being saved", "error_class", netguard.ErrorClass(err))
					failing = true
				} else if err == nil {
					failing = false
				}
			case <-p.stop:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
}

// Flush writes the changed families to disk. It does nothing when the
// registry is not open. Writers are never stopped: the batch is built from
// atomic reads and written holding only flushMu, which Add never takes.
func (r *Registry) Flush() error {
	cur := r.current()
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	r.mu.RLock()
	p := r.persist
	families := make([]*Counter, 0, len(r.families))
	for _, c := range r.families {
		families = append(families, c)
	}
	r.mu.RUnlock()
	if p == nil {
		return nil
	}
	hourChanged := p.flushedHour != cur
	batch := new(leveldb.Batch)
	type mark struct {
		c *Counter
		t uint64
	}
	var marks []mark
	for _, c := range families {
		if c.total.Load() == c.flushT && !hourChanged {
			continue
		}
		// Buckets before the total, so a bucket never exceeds the total.
		for h := cur - HistoryHours; h <= cur; h++ {
			if v := c.at(h); v > 0 {
				batch.Put(hourKey(h, c.spec.Name), u64(v))
			}
		}
		total := c.total.Load()
		batch.Put([]byte(totalPrefix+c.spec.Name), u64(total))
		marks = append(marks, mark{c, total})
	}
	if batch.Len() > 0 {
		if err := p.db.Write(batch, nil); err != nil {
			r.flushFailed.Store(true)
			return fmt.Errorf("flush counters: %w", err)
		}
	}
	for _, m := range marks {
		m.c.flushT = m.t
	}
	if hourChanged {
		if err := p.prune(); err != nil {
			r.flushFailed.Store(true)
			return err
		}
		p.flushedHour = cur
	}
	r.flushFailed.Store(false)
	return nil
}

// prune keeps the newest HistoryHours+1 distinct hours on disk and deletes
// the older ones. It counts hours stored, not wall-clock time, so a clock
// that jumps ahead removes one old hour per new hour at most and never
// wipes history at once.
func (p *persister) prune() error {
	it := p.db.NewIterator(util.BytesPrefix([]byte(hourPrefix)), nil)
	var hours []int64
	var keys [][]byte
	for it.Next() {
		hs, _, ok := strings.Cut(string(it.Key()[len(hourPrefix):]), ":")
		h, err := strconv.ParseInt(hs, 10, 64)
		if !ok || err != nil {
			continue
		}
		if len(hours) == 0 || hours[len(hours)-1] != h {
			hours = append(hours, h)
		}
		keys = append(keys, append([]byte(nil), it.Key()...))
	}
	it.Release()
	if len(hours) <= HistoryHours+1 {
		return nil
	}
	oldest := hours[len(hours)-HistoryHours-1] // first hour kept
	batch := new(leveldb.Batch)
	for _, k := range keys {
		hs, _, _ := strings.Cut(string(k[len(hourPrefix):]), ":")
		if h, _ := strconv.ParseInt(hs, 10, 64); h < oldest {
			batch.Delete(k)
		}
	}
	if err := p.db.Write(batch, nil); err != nil {
		return fmt.Errorf("prune counters: %w", err)
	}
	return nil
}

// Close stops the flusher, writes the set a last time and closes the
// database. It is safe to call more than once.
func (r *Registry) Close() error {
	r.mu.RLock()
	p := r.persist
	r.mu.RUnlock()
	if p == nil {
		return nil
	}
	var err error
	p.once.Do(func() {
		close(p.stop)
		r.mu.RLock()
		started := p.started
		r.mu.RUnlock()
		if started {
			<-p.done
		}
		err = r.Flush()
		r.mu.Lock()
		r.persist = nil
		r.mu.Unlock()
		if cerr := p.db.Close(); err == nil {
			err = cerr
		}
	})
	return err
}

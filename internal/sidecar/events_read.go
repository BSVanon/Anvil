package sidecar

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type eventQuery struct {
	after    uint64
	limit    int
	wait     time.Duration
	families [familyCount]bool
}

type eventPage struct {
	Events []Event `json:"events"`
	Next   uint64  `json:"next"`
	Oldest uint64  `json:"oldest"`
	// Dropped counts events lost to a full queue, a failed write or a
	// discarded subscription, plus unreadable records skipped on reads, since
	// the daemon started. It resets to zero on restart.
	Dropped uint64 `json:"dropped"`
	// Epoch changes on repair or reset.
	Epoch string `json:"epoch"`

	limited bool // the scan limit ended the page before its limit of matches
}

var errJournalOpening = errors.New("event journal opening")

func parseEventQuery(raw string, entry Entry) (eventQuery, int) {
	query := eventQuery{limit: 100}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return query, http.StatusBadRequest
	}
	for key, list := range values {
		if len(list) != 1 {
			return query, http.StatusBadRequest
		}
		if key == "families" {
			continue
		}
		n, err := strconv.ParseUint(list[0], 10, 64)
		if err != nil {
			return query, http.StatusBadRequest
		}
		switch {
		case key == "after":
			query.after = n
		case key == "limit" && n >= 1 && n <= 1000:
			query.limit = int(n)
		case key == "wait" && n <= 30:
			query.wait = time.Duration(n) * time.Second
		default:
			return query, http.StatusBadRequest
		}
	}
	var granted [familyCount]bool
	for _, name := range entry.Events {
		family, _ := parseFamily(name)
		granted[family] = true
	}
	if _, ok := values["families"]; !ok {
		query.families = granted
	} else {
		for name := range strings.SplitSeq(values.Get("families"), ",") {
			family, ok := parseFamily(name)
			if !ok || !granted[family] {
				return query, http.StatusForbidden
			}
			query.families[family] = true
		}
	}
	if query.families == ([familyCount]bool{}) {
		return query, http.StatusForbidden
	}
	return query, 0
}

func (c *Control) acquireRead(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reads[name] >= 4 {
		return false
	}
	c.reads[name]++
	return true
}

func (c *Control) releaseRead(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads[name]--
	if c.reads[name] == 0 {
		delete(c.reads, name)
	}
}

// serveEvents answers one read. Every page carries "epoch", the id of the
// journal it came from. A side-car that sees the epoch change must resync from
// "oldest": a repair may have dropped records or a reset may have restarted
// the sequence.
func (c *Control) serveEvents(w http.ResponseWriter, r *http.Request, entry Entry, generation context.Context) {
	query, refusal := parseEventQuery(r.URL.RawQuery, entry)
	switch refusal {
	case http.StatusBadRequest:
		controlError(w, refusal, "ERR_SIDECAR_QUERY")
		return
	case http.StatusForbidden:
		controlError(w, refusal, "ERR_SIDECAR_SCOPE")
		return
	}
	if !c.acquireRead(entry.Name) {
		controlError(w, http.StatusTooManyRequests, "ERR_SIDECAR_CONCURRENCY")
		return
	}
	defer c.releaseRead(entry.Name)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(generation, cancel)
	defer stop()
	timer := time.NewTimer(query.wait)
	defer timer.Stop()
	for {
		page, changed, expired, err := c.journal.read(ctx, query)
		if generation.Err() != nil {
			controlError(w, http.StatusUnauthorized, "ERR_SIDECAR_AUTH")
			return
		}
		if ctx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, errJournalOpening):
			w.Header().Set("Retry-After", "1")
			controlError(w, http.StatusServiceUnavailable, "ERR_SIDECAR_JOURNAL_OPENING")
			return
		case err != nil:
			controlError(w, http.StatusServiceUnavailable, "ERR_SIDECAR_JOURNAL")
			return
		case expired:
			controlJSON(w, http.StatusGone, struct {
				Status string `json:"status"`
				Code   string `json:"code"`
				Oldest uint64 `json:"oldest"`
				Epoch  string `json:"epoch"`
			}{"error", "ERR_SIDECAR_CURSOR_EXPIRED", page.Oldest, page.Epoch})
			return
		case len(page.Events) != 0 || query.wait == 0 || page.limited:
			controlJSON(w, http.StatusOK, page)
			return
		}
		query.after = page.Next
		select {
		case <-ctx.Done():
			if generation.Err() != nil {
				controlError(w, http.StatusUnauthorized, "ERR_SIDECAR_AUTH")
			}
			return
		case <-timer.C:
			query.wait = 0 // Take a final snapshot at the deadline.
		case <-changed:
		case <-c.journal.shut:
			return
		}
	}
}

type journalView struct {
	snap    *leveldb.Snapshot
	epoch   string
	changed <-chan struct{}
}

// snapshot pins the open database for one read. Reads continue from an open
// database even after a write fault; only a journal that never opened errors.
func (j *Journal) snapshot() (journalView, error) {
	j.mu.Lock()
	view := journalView{changed: j.changed}
	if j.closed {
		j.mu.Unlock()
		return view, leveldb.ErrClosed
	}
	if j.opening {
		j.mu.Unlock()
		return view, errJournalOpening
	}
	db := j.db
	if db == nil || j.queue == nil {
		fault := j.fault
		j.mu.Unlock()
		if fault {
			return view, leveldb.ErrClosed
		}
		return view, nil
	}
	j.readers.Add(1)
	j.mu.Unlock()
	snap, err := db.GetSnapshot()
	if err != nil {
		j.readers.Done()
		return view, err
	}
	view.snap, view.epoch = snap, db.epoch
	return view, nil
}

func (j *Journal) read(ctx context.Context, query eventQuery) (eventPage, <-chan struct{}, bool, error) {
	page := eventPage{Events: []Event{}, Next: query.after, Dropped: j.droppedN.Load()}
	view, err := j.snapshot()
	if err != nil || view.snap == nil {
		return page, view.changed, false, err
	}
	defer j.readers.Done()
	defer view.snap.Release()
	changed := view.changed
	page.Epoch = view.epoch
	next, err := eventNext(view.snap)
	if err != nil {
		return page, changed, false, err
	}
	it := view.snap.NewIterator(&util.Range{Limit: eventKey(math.MaxUint64)}, nil)
	defer it.Release()
	page.Oldest = next
	if it.First() && len(it.Key()) == 8 {
		page.Oldest = binary.BigEndian.Uint64(it.Key())
	}
	if err := it.Error(); err != nil {
		return page, changed, false, err
	}
	// A cursor below the oldest event, or beyond the high-water mark (the
	// journal restarted its sequence), cannot continue: the side-car resyncs.
	if page.Oldest > 0 && query.after < page.Oldest-1 {
		return page, changed, true, nil
	}
	if query.after >= next {
		return page, changed, true, nil
	}
	skipped := 0
	scanned := 0
	for ok := it.Seek(eventKey(query.after + 1)); ok && len(it.Key()) == 8; ok = it.Next() {
		if err := ctx.Err(); err != nil {
			j.noteDropped(skipped)
			return page, changed, false, err
		}
		var event Event
		page.Next = binary.BigEndian.Uint64(it.Key())
		scanned++
		if err := json.Unmarshal(it.Value(), &event); err != nil {
			skipped++
		} else if family, ok := parseFamily(event.Family); ok && query.families[family] {
			page.Events = append(page.Events, event)
			if len(page.Events) == query.limit {
				break
			}
		}
		if scanned >= j.scanLimit {
			// Few matches in a long run of other families: hand back what
			// matched and the last scanned seq so the side-car continues.
			page.limited = true
			break
		}
	}
	page.Dropped = j.noteDropped(skipped)
	return page, changed, false, it.Error()
}

package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func journalOpen(j *Journal) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.db != nil
}

func journalIdle(j *Journal) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.db == nil && j.worker == nil && j.queue == nil
}

// A journal directory left from a past grant opens nothing and starts nothing
// on a boot where no side-car is granted events.
func TestNoGrantOpensNothingEvenWithOldJournal(t *testing.T) {
	f := eventControl(t, "chain.tip")
	f.journal.RecordTip(1, testHash("tip"))
	waitForSeq(t, f.journal, 1)
	f.entry.Events = nil
	require.NoError(t, f.registry.Set(f.entry))
	f.Close()
	_, err := os.Stat(filepath.Join(f.dir, "sidecar-events"))
	require.NoError(t, err)

	before := runtime.NumGoroutine()
	registry := New(f.dir, nil)
	control := registry.EnableControl(f.dir, ":65535")
	t.Cleanup(control.Close)
	require.NoError(t, registry.Load())
	require.True(t, journalIdle(control.journal))
	require.Nil(t, control.listener)
	require.Eventually(t, func() bool { return runtime.NumGoroutine() <= before }, time.Second, 10*time.Millisecond)
}

// The ticker prunes expired events while a grant is present.
func TestTickerPrunesWhileGranted(t *testing.T) {
	f := eventControlWith(t, 10*time.Millisecond, "chain.tip")
	j := f.journal
	var clock atomic.Int64
	clock.Store(1710000000)
	j.mu.Lock()
	j.now = func() time.Time { return time.Unix(clock.Load(), 0) }
	j.mu.Unlock()
	j.RecordTip(1, testHash("a"))
	j.RecordTip(2, testHash("b"))
	waitForSeq(t, j, 2)

	clock.Add(int64(eventMaxAge/time.Second) + 3600)
	require.Eventually(t, func() bool {
		w := f.request(t, "?after=0", uint64(time.Now().UnixNano()))
		return w.Code == http.StatusGone && bytes.Contains(w.Body.Bytes(), []byte(`"oldest":3`))
	}, 3*time.Second, 10*time.Millisecond)
	require.True(t, journalOpen(j), "a granted journal stays open")
}

// The moment the last grant goes away, with stored events still unexpired, the
// worker ends and the database closes. The data stays on disk and a later
// grant reopens it.
func TestRemovingLastGrantStopsWorkerAndClosesDB(t *testing.T) {
	f := eventControl(t, "chain.tip")
	j := f.journal
	j.RecordTip(1, testHash("a"))
	waitForSeq(t, j, 1)
	j.mu.Lock()
	worker := j.worker.done
	j.mu.Unlock()

	f.entry.Events = nil
	require.NoError(t, f.registry.Set(f.entry))
	select {
	case <-worker:
	case <-time.After(3 * time.Second):
		t.Fatal("worker still running after the last grant went away")
	}
	require.Eventually(t, func() bool { return journalIdle(j) }, 3*time.Second, 5*time.Millisecond)
	_, err := os.Stat(filepath.Join(f.dir, "sidecar-events"))
	require.NoError(t, err, "the journal stays on disk")

	f.entry.Events = []string{"chain.tip"}
	require.NoError(t, f.registry.Set(f.entry))
	waitForOpen(t, j)
	j.RecordTip(2, testHash("b"))
	waitForSeq(t, j, 2)
}

func TestControlCloseTwiceAndReloadAfterClose(t *testing.T) {
	f := eventControl(t, "chain.tip")
	require.NotNil(t, f.listener)
	f.Close()
	f.Close()
	f.entry.Events = []string{"chain.tip", "chain.reorg"}
	require.NoError(t, f.registry.Set(f.entry))
	require.NoError(t, f.registry.Load())
	f.retryListener()
	require.Nil(t, f.listener)
	require.True(t, journalIdle(f.journal), "no worker started after Close")
}

// Boot never waits for the journal to open.
func TestBootDoesNotWaitForSlowJournalOpen(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sidecar-events"), 0700))
	registry := New(dir, nil)
	control := registry.EnableControl(dir, ":65535")
	gate, opened := make(chan struct{}), make(chan struct{})
	var once sync.Once
	control.journal.openDB = func(path string, now time.Time, limit uint64) (*eventDB, error) {
		once.Do(func() { close(opened) })
		<-gate
		return openEventDB(path, now, limit)
	}
	t.Cleanup(control.Close)
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(gate) }) })
	entry := DefaultEntry("demo", "http://127.0.0.1:1")
	entry.Events = []string{"chain.tip"}

	start := time.Now()
	require.NoError(t, registry.Add(entry))
	require.NoError(t, registry.Load())
	require.Less(t, time.Since(start), time.Second)
	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("worker never began opening the journal")
	}
	require.False(t, journalOpen(control.journal))
	release.Do(func() { close(gate) })
	waitForOpen(t, control.journal)
}

// A full queue at shutdown is one synced batch and Close returns promptly.
func TestCloseWithFullQueueIsOneBatch(t *testing.T) {
	f := eventControl(t, "message.received")
	j := f.journal
	j.RecordMessage("recipient", "message")
	waitForSeq(t, j, 1)
	j.mu.Lock() // The writer cannot take a batch while the queue fills.
	for range eventQueueCapacity {
		j.RecordMessage("recipient", "message")
	}
	done := make(chan struct{})
	go func() {
		f.Close()
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	j.mu.Unlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return within 2s with a full queue")
	}
	require.Less(t, time.Since(start), 2*time.Second)

	reopened := newJournal(f.dir, slog.Default())
	reopened.subscribe([]Entry{f.entry})
	t.Cleanup(reopened.close)
	waitForOpen(t, reopened)
	waitForSeq(t, reopened, eventQueueCapacity+1)
}

// The read page reports events dropped since the daemon started.
func TestReadReportsDroppedEvents(t *testing.T) {
	f := eventControl(t, "message.received")
	j := f.journal
	j.mu.Lock()
	for range eventQueueCapacity + eventBatchLimit + 5 {
		j.RecordMessage("recipient", "message")
	}
	j.active.Store(nil) // Nothing flushes when the writer is released.
	j.mu.Unlock()
	w := f.request(t, "", 1)
	require.Equal(t, http.StatusOK, w.Code)
	var page eventPage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.GreaterOrEqual(t, page.Dropped, uint64(1))
	require.Contains(t, w.Body.String(), `"dropped":`)
}

// A read scans a bounded number of stored events. When the bound is hit
// before enough matches, the page returns what matched and the last scanned seq.
func TestReadScanLimitContinuesFromLastScanned(t *testing.T) {
	f := eventControl(t, "chain.tip", "watch.tx")
	j := f.journal
	j.scanLimit = 5
	for i := uint32(1); i <= 12; i++ {
		j.RecordTip(i, testHash("tip"))
	}
	j.RecordWatch("address", "txid", "")
	waitForSeq(t, j, 13)
	after := uint64(0)
	pages := 0
	var found []Event
	for len(found) == 0 && pages < 10 {
		w := f.request(t, "?families=watch.tx&after="+itoa(after), uint64(100+pages))
		require.Equal(t, http.StatusOK, w.Code)
		var page eventPage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		require.Greater(t, page.Next, after)
		after, found = page.Next, page.Events
		pages++
	}
	require.Len(t, found, 1)
	require.Equal(t, 3, pages)
	require.Equal(t, uint64(13), after)
}

func TestOverlayOutputsCapped(t *testing.T) {
	f := eventControl(t, "overlay.admitted")
	j := f.journal
	outputs := make([]uint32, maxEventOutputs+500)
	j.RecordOverlay("topic", testHash("big"), outputs)
	j.RecordOverlay("topic", testHash("small"), outputs[:3])
	waitForSeq(t, j, 2)
	w := f.request(t, "", 1)
	var page eventPage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.Len(t, page.Events, 2)
	var big, small struct {
		Outputs   []uint32
		Truncated bool
	}
	require.NoError(t, json.Unmarshal(page.Events[0].Data, &big))
	require.NoError(t, json.Unmarshal(page.Events[1].Data, &small))
	require.Len(t, big.Outputs, maxEventOutputs)
	require.True(t, big.Truncated)
	require.Len(t, small.Outputs, 3)
	require.False(t, small.Truncated)
}

// Closing waits for in-flight reads, and long polls end promptly.
func TestCloseWaitsForReadsAndEndsLongPolls(t *testing.T) {
	f := eventControl(t, "chain.tip")
	polled := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		f.withAuth(f.serveEvents)(w, eventRequest("/sidecar/v1/events?wait=30", f.entry.Name, f.secret, 1, time.Now(), nil))
		polled <- w
	}()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	f.Close()
	select {
	case <-polled:
	case <-time.After(2 * time.Second):
		t.Fatal("long poll outlived close")
	}
	require.Less(t, time.Since(start), 2*time.Second)

	// An in-flight read holds the database open until it finishes.
	g := eventControl(t, "chain.tip")
	g.journal.RecordTip(1, testHash("tip"))
	waitForSeq(t, g.journal, 1)
	view, err := g.journal.snapshot()
	require.NoError(t, err)
	require.NotNil(t, view.snap)
	release := sync.OnceFunc(func() {
		view.snap.Release()
		g.journal.readers.Done()
	})
	t.Cleanup(release)
	closed := make(chan struct{})
	go func() {
		g.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("close returned under an in-flight read")
	case <-time.After(150 * time.Millisecond):
	}
	_, err = view.snap.Get(eventKey(1), nil)
	require.NoError(t, err, "the pinned snapshot is still readable")
	release()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("close never returned after the read finished")
	}
}

// A write fault stops the writer only. Stored events stay readable.
func TestReadsContinueAfterWriteFault(t *testing.T) {
	f := eventControl(t, "chain.tip")
	j := f.journal
	j.RecordTip(1, testHash("tip"))
	waitForSeq(t, j, 1)
	j.mu.Lock()
	j.fault = true
	j.mu.Unlock()
	w := f.request(t, "", 1)
	require.Equal(t, http.StatusOK, w.Code)
	var page eventPage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.Len(t, page.Events, 1)
}

// A journal LevelDB cannot read is moved aside with a coded warning. The
// sequence restarts, so a cursor beyond the new high-water mark answers 410
// with "oldest" and the side-car resyncs instead of waiting silently.
func TestUnreadableJournalMovedAsideAndCursorsResync(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sidecar-events")
	require.NoError(t, os.Mkdir(path, 0700))
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put(eventKey(4), []byte(`{"seq":4,"time":1,"family":"chain.tip","data":{}}`), nil))
	require.NoError(t, db.Put(eventKey(5), []byte("not json"), nil))
	require.NoError(t, db.Put(nextEventKey, eventKey(6), nil))
	require.NoError(t, db.Close())

	var logs bytes.Buffer
	j := newJournal(dir, slog.New(slog.NewTextHandler(&logs, nil)))
	entry := DefaultEntry("demo", "http://127.0.0.1:1")
	entry.Events = []string{"chain.tip"}
	j.subscribe([]Entry{entry})
	t.Cleanup(j.close)
	waitForOpen(t, j)
	require.Contains(t, logs.String(), "ERR_SIDECAR_JOURNAL_RESET")
	aside, err := filepath.Glob(path + ".corrupt-*")
	require.NoError(t, err)
	require.Len(t, aside, 1)

	query := eventQuery{after: 5, limit: 10}
	query.families[chainTip] = true
	page, _, expired, err := j.read(context.Background(), query)
	require.NoError(t, err)
	require.True(t, expired)
	require.Equal(t, uint64(1), page.Oldest)
	j.RecordTip(1, testHash("tip"))
	waitForSeq(t, j, 1)
}

// Recovery keeps the sequence: a damaged manifest must not restart the
// numbering below a side-car's cursor.
func TestDamagedManifestRecoversAndKeepsSequence(t *testing.T) {
	f := eventControl(t, "chain.tip")
	for i := uint32(1); i <= 3; i++ {
		f.journal.RecordTip(i, testHash("tip"))
	}
	waitForSeq(t, f.journal, 3)
	epoch := readEpoch(t, f.journal)
	f.Close()
	path := filepath.Join(f.dir, "sidecar-events")
	manifests, err := filepath.Glob(filepath.Join(path, "MANIFEST-*"))
	require.NoError(t, err)
	require.NotEmpty(t, manifests)
	for _, manifest := range manifests {
		require.NoError(t, os.WriteFile(manifest, []byte("garbage"), 0600))
	}

	j := newJournal(f.dir, slog.Default())
	j.subscribe([]Entry{f.entry})
	t.Cleanup(j.close)
	waitForOpen(t, j)
	require.NotEqual(t, epoch, readEpoch(t, j), "repair rotates the epoch")
	query := eventQuery{after: 3, limit: 10}
	query.families[chainTip] = true
	page, _, expired, err := j.read(context.Background(), query)
	require.NoError(t, err)
	// Recovery keeps the high-water mark, so the cursor at 3 is caught up.
	require.Equal(t, uint64(3), page.Next)
	require.Empty(t, page.Events)
	require.False(t, expired)
}

func itoa(n uint64) string {
	data, _ := json.Marshal(n)
	return string(data)
}

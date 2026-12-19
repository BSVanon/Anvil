package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func waitForStartupCheck(t *testing.T, j *Journal) {
	t.Helper()
	j.mu.Lock()
	opening, changed := j.opening, j.changed
	j.mu.Unlock()
	if opening {
		waitForJournalSignal(t, changed)
	}
}

func waitForJournalSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for journal")
	}
}

func currentWorker(j *Journal) *eventWorker {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.worker
}

func journalGate(t *testing.T) (chan struct{}, func()) {
	t.Helper()
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	return gate, release
}

type pausedEvent struct {
	entered chan struct{}
	gate    <-chan struct{}
}

func (p pausedEvent) MarshalJSON() ([]byte, error) {
	close(p.entered)
	<-p.gate
	return []byte(`{}`), nil
}

func TestWorkerOwnsJournalThroughRevokeRegrantRevoke(t *testing.T) {
	for range 20 {
		j, entry := grantedJournal(t, t.TempDir())
		j.subscribe([]Entry{entry})
		j.RecordTip(1, testHash("tip"))
		waitForSeq(t, j, 1)
		worker := currentWorker(j)
		gate, release := journalGate(t)
		paused := pausedEvent{entered: make(chan struct{}), gate: gate}
		j.enqueue(j.subscription(chainTip), paused)
		waitForJournalSignal(t, paused.entered)

		j.subscribe(nil)
		j.subscribe([]Entry{entry})
		j.RecordTip(2, testHash("queued on re-grant"))
		j.subscribe(nil)
		require.Same(t, worker, currentWorker(j))
		require.True(t, journalOpen(j), "A still owns its open database")
		select {
		case <-worker.done:
			t.Fatal("worker completed while its batch was paused")
		default:
		}

		release()
		waitForJournalSignal(t, worker.done)
		require.True(t, journalIdle(j))
		require.Equal(t, uint64(2), j.droppedN.Load())

		j.subscribe([]Entry{entry})
		waitForOpen(t, j)
		page, _, expired, err := j.read(context.Background(), eventQuery{after: 1, limit: 10})
		require.NoError(t, err)
		require.False(t, expired)
		require.Equal(t, uint64(1), page.Next)
		j.close()
	}
}

func TestCloseDuringFirstWriteOpen(t *testing.T) {
	dir := t.TempDir()
	j, entry := grantedJournal(t, dir)
	require.Equal(t, 2*time.Second, j.closeWait)
	j.closeWait = 50 * time.Millisecond
	gate, release := journalGate(t)
	opening := make(chan struct{})
	j.openDB = func(path string, now time.Time, limit uint64) (*eventDB, error) {
		close(opening)
		<-gate
		return openEventDB(path, now, limit)
	}
	j.subscribe([]Entry{entry})
	j.RecordTip(1, testHash("must be dropped"))
	waitForJournalSignal(t, opening)
	worker := currentWorker(j)

	start := time.Now()
	closed := make(chan struct{})
	go func() { j.close(); close(closed) }()
	waitForJournalSignal(t, closed)
	require.Less(t, time.Since(start), time.Second)
	select {
	case <-worker.done:
		t.Fatal("the open was still blocked when Close returned")
	default:
	}
	j.subscribe([]Entry{entry})
	require.Nil(t, j.subscription(chainTip))
	release()
	waitForJournalSignal(t, worker.done)
	require.True(t, journalIdle(j))
	require.Equal(t, uint64(1), j.droppedN.Load())

	db, err := leveldb.OpenFile(j.path, nil)
	require.NoError(t, err, "the departing worker released the file lock")
	defer db.Close()
	_, err = db.Get(eventKey(1), nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)
}

func TestCloseBoundedWhileBatchIsPaused(t *testing.T) {
	j, entry := grantedJournal(t, t.TempDir())
	j.closeWait = 50 * time.Millisecond
	j.subscribe([]Entry{entry})
	j.RecordTip(1, testHash("tip"))
	waitForSeq(t, j, 1)
	worker := currentWorker(j)
	gate, release := journalGate(t)
	paused := pausedEvent{entered: make(chan struct{}), gate: gate}
	j.enqueue(j.subscription(chainTip), paused)
	waitForJournalSignal(t, paused.entered)

	start := time.Now()
	closed := make(chan struct{})
	go func() { j.close(); close(closed) }()
	waitForJournalSignal(t, closed)
	require.Less(t, time.Since(start), time.Second)
	release()
	waitForJournalSignal(t, worker.done)
	require.Equal(t, uint64(1), j.droppedN.Load())
	db, err := leveldb.OpenFile(j.path, nil)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Get(eventKey(2), nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)
}

func TestStopDuringUnreadableOpenLeavesFilesAlone(t *testing.T) {
	for _, closed := range []bool{false, true} {
		dir := t.TempDir()
		j, entry := grantedJournal(t, dir)
		j.closeWait = 50 * time.Millisecond
		require.NoError(t, os.Mkdir(j.path, 0700))
		backup := j.path + ".corrupt-1"
		require.NoError(t, os.Mkdir(backup, 0700))
		gate, release := journalGate(t)
		opening := make(chan struct{})
		j.openDB = func(_ string, _ time.Time, _ uint64) (*eventDB, error) {
			close(opening)
			<-gate
			return nil, errJournalUnreadable
		}
		j.subscribe([]Entry{entry})
		waitForJournalSignal(t, opening)
		worker := currentWorker(j)
		if closed {
			j.close()
		} else {
			j.subscribe(nil)
		}
		release()
		waitForJournalSignal(t, worker.done)
		children, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, children, 2)
		require.DirExists(t, j.path)
		require.DirExists(t, backup)
		require.True(t, journalIdle(j))
	}
}

func TestRetiredSubscriptionCannotEnqueueAfterFinalDrain(t *testing.T) {
	j, entry := grantedJournal(t, t.TempDir())
	j.subscribe([]Entry{entry})
	old := j.subscription(chainTip)
	worker := currentWorker(j)
	j.subscribe(nil)
	waitForJournalSignal(t, worker.done)
	j.enqueue(old, nil)
	require.Empty(t, old.queue)
	require.Equal(t, uint64(1), j.droppedN.Load())
}

func TestOpeningReplyAcrossRestart(t *testing.T) {
	f := eventControl(t, "chain.tip")
	f.journal.RecordTip(1, testHash("tip"))
	waitForSeq(t, f.journal, 1)
	epoch := readEpoch(t, f.journal)
	f.journal.close()

	j, entry := grantedJournal(t, f.dir)
	gate, release := journalGate(t)
	opening := make(chan struct{})
	j.openDB = func(path string, now time.Time, limit uint64) (*eventDB, error) {
		close(opening)
		<-gate
		return openEventDB(path, now, limit)
	}
	j.subscribe([]Entry{entry})
	waitForJournalSignal(t, opening)
	f.journal = j

	response := f.request(t, "", 1)
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Equal(t, "1", response.Header().Get("Retry-After"))
	require.Contains(t, response.Body.String(), "ERR_SIDECAR_JOURNAL_OPENING")
	release()
	waitForOpen(t, j)
	response = f.request(t, "", 2)
	require.Equal(t, http.StatusOK, response.Code)
	var page eventPage
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	require.Equal(t, epoch, page.Epoch)
}

func TestAheadOfHeadReturnsOldestRetained(t *testing.T) {
	f := eventControl(t, "chain.tip")
	for seq := uint32(1); seq <= 10; seq++ {
		f.journal.RecordTip(seq, testHash("tip"))
	}
	waitForSeq(t, f.journal, 10)
	response := f.request(t, "?after=100", 1)
	require.Equal(t, http.StatusGone, response.Code)
	require.Contains(t, response.Body.String(), "ERR_SIDECAR_CURSOR_EXPIRED")
	var cursor struct{ Oldest uint64 }
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &cursor))
	require.Equal(t, uint64(1), cursor.Oldest)
	response = f.request(t, "?after="+itoa(cursor.Oldest-1), 2)
	require.Equal(t, http.StatusOK, response.Code)
	var page eventPage
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	require.Len(t, page.Events, 10)
}

func TestReadSkipsMalformedRecordAndAdvances(t *testing.T) {
	f := eventControl(t, "chain.tip")
	for seq := uint32(1); seq <= 3; seq++ {
		f.journal.RecordTip(seq, testHash("tip"))
	}
	waitForSeq(t, f.journal, 3)
	f.journal.close()

	j, entry := grantedJournal(t, f.dir)
	db, err := leveldb.OpenFile(j.path, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put(eventKey(2), []byte("not JSON"), nil))
	require.NoError(t, db.Close())
	j.scanLimit = 1
	j.subscribe([]Entry{entry})
	waitForOpen(t, j)
	f.journal = j
	response := f.request(t, "?after=1", 1)
	require.Equal(t, http.StatusOK, response.Code)
	var page eventPage
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	require.Empty(t, page.Events)
	require.Equal(t, uint64(2), page.Next)
	require.Equal(t, uint64(1), page.Dropped)
	require.Equal(t, uint64(1), j.droppedN.Load())

	response = f.request(t, "?after=2", 2)
	require.Equal(t, http.StatusOK, response.Code)
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	require.Len(t, page.Events, 1)
	require.Equal(t, uint64(3), page.Next)
	require.Equal(t, uint64(1), page.Dropped)
}

func TestBackupCleanupUsesLiteralDataDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "data*?[ab]")
	sibling := filepath.Join(parent, "dataxa")
	for _, path := range []string{dir, sibling} {
		require.NoError(t, os.Mkdir(path, 0700))
		require.NoError(t, os.Mkdir(filepath.Join(path, "sidecar-events.corrupt-1"), 0700))
	}
	j, entry := grantedJournal(t, dir)
	require.NoError(t, os.Mkdir(j.path, 0700))
	unrelated := j.path + ".corrupt-other"
	require.NoError(t, os.Mkdir(unrelated, 0700))
	regular := j.path + ".corrupt-2"
	require.NoError(t, os.WriteFile(regular, nil, 0600))
	originalOpen := j.openDB
	j.openDB = func(path string, now time.Time, limit uint64) (*eventDB, error) {
		if _, err := os.Stat(j.path + ".corrupt-1"); !errors.Is(err, os.ErrNotExist) {
			return nil, errJournalUnreadable
		}
		return originalOpen(path, now, limit)
	}
	j.subscribe([]Entry{entry})
	waitForOpen(t, j)
	require.NoDirExists(t, j.path+".corrupt-1")
	require.DirExists(t, filepath.Join(sibling, "sidecar-events.corrupt-1"))
	require.DirExists(t, unrelated)
	require.FileExists(t, regular)
}

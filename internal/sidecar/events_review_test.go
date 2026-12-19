package sidecar

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func grantedJournal(t *testing.T, dir string) (*Journal, Entry) {
	t.Helper()
	j := newJournal(dir, slog.Default())
	entry := DefaultEntry("demo", "http://127.0.0.1:1")
	entry.Events = []string{"chain.tip"}
	t.Cleanup(j.close)
	return j, entry
}

func readEpoch(t *testing.T, j *Journal) string {
	t.Helper()
	query := eventQuery{limit: 10}
	query.families[chainTip] = true
	page, _, _, err := j.read(context.Background(), query)
	require.NoError(t, err)
	return page.Epoch
}

// A transient I/O error is a fault: nothing moves, and the writer retries.
func TestTransientOpenErrorDoesNotMoveJournal(t *testing.T) {
	dir := t.TempDir()
	j, entry := grantedJournal(t, dir)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sidecar-events"), 0700))
	j.tick = 10 * time.Millisecond
	var failing sync.Mutex
	broken := true
	j.openDB = func(path string, now time.Time, limit uint64) (*eventDB, error) {
		failing.Lock()
		defer failing.Unlock()
		if broken {
			return nil, errors.New("input/output error")
		}
		return openEventDB(path, now, limit)
	}
	j.subscribe([]Entry{entry})
	require.Eventually(t, func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.fault
	}, 3*time.Second, 5*time.Millisecond)
	aside, err := filepath.Glob(filepath.Join(dir, "sidecar-events.corrupt-*"))
	require.NoError(t, err)
	require.Empty(t, aside)

	failing.Lock()
	broken = false
	failing.Unlock()
	waitForOpen(t, j) // The ticker retried the open.
}

// A record that does not parse, and LevelDB corruption, both read as
// unreadable; an I/O style error does not.
func TestOnlyCorruptionIsUnreadable(t *testing.T) {
	require.True(t, isCorruption(errJournalUnreadable))
	require.False(t, isCorruption(errors.New("input/output error")))
	dir := filepath.Join(t.TempDir(), "j")
	db, err := leveldb.OpenFile(dir, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put(eventKey(1), []byte("not json"), nil))
	require.NoError(t, db.Close())
	_, err = openEventDB(dir, time.Now(), 10)
	require.ErrorIs(t, err, errJournalUnreadable)
}

// The epoch is stored in the journal: it survives restart and changes on reset.
func TestEpochSurvivesRestartAndChangesOnReset(t *testing.T) {
	dir := t.TempDir()
	j, entry := grantedJournal(t, dir)
	j.subscribe([]Entry{entry})
	j.RecordTip(1, testHash("a"))
	waitForSeq(t, j, 1)
	epoch := readEpoch(t, j)
	require.Len(t, epoch, 16)
	j.close()

	again, _ := grantedJournal(t, dir)
	again.subscribe([]Entry{entry})
	waitForOpen(t, again)
	require.Equal(t, epoch, readEpoch(t, again))
	again.close()

	// Damage a record so the journal is unreadable and gets reset.
	path := filepath.Join(dir, "sidecar-events")
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put(eventKey(1), []byte("not json"), nil))
	require.NoError(t, db.Close())
	reset, _ := grantedJournal(t, dir)
	reset.subscribe([]Entry{entry})
	waitForOpen(t, reset)
	fresh := readEpoch(t, reset)
	require.Len(t, fresh, 16)
	require.NotEqual(t, epoch, fresh)
}

// Only the newest set-aside journal is kept.
func TestOlderCorruptJournalsRemoved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sidecar-events")
	for _, name := range []string{"sidecar-events.corrupt-1", "sidecar-events.corrupt-2"} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, name), 0700))
	}
	require.NoError(t, os.Mkdir(path, 0700))
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put(eventKey(1), []byte("not json"), nil))
	require.NoError(t, db.Close())
	j, entry := grantedJournal(t, dir)
	j.subscribe([]Entry{entry})
	waitForOpen(t, j)
	aside, err := filepath.Glob(path + ".corrupt-*")
	require.NoError(t, err)
	require.Len(t, aside, 1)
	require.NotEqual(t, path+".corrupt-1", aside[0])
	require.NotEqual(t, path+".corrupt-2", aside[0])
}

// close does not wait on a worker stuck opening: it returns, and the worker
// closes that database itself when the open finishes.
func TestCloseBoundedWhenOpenIsStuck(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sidecar-events"), 0700))
	j, entry := grantedJournal(t, dir)
	require.Equal(t, 2*time.Second, j.closeWait)
	j.closeWait = 100 * time.Millisecond
	gate, opened := make(chan struct{}), make(chan struct{})
	var once sync.Once
	j.openDB = func(path string, now time.Time, limit uint64) (*eventDB, error) {
		once.Do(func() { close(opened) })
		<-gate
		return openEventDB(path, now, limit)
	}
	j.subscribe([]Entry{entry})
	<-opened
	closed := make(chan struct{})
	go func() { j.close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		close(gate)
		t.Fatal("close waited on the stuck open")
	}
	j.mu.Lock()
	worker := j.worker.done
	j.mu.Unlock()
	close(gate)
	select {
	case <-worker:
	case <-time.After(3 * time.Second):
		t.Fatal("worker never exited after the open finished")
	}
	require.False(t, journalOpen(j))
}

// Events queued before a revoke and a re-grant are discarded and counted.
func TestRevokeThenRegrantCountsDiscardedAsDropped(t *testing.T) {
	f := eventControl(t, "chain.tip")
	j := f.journal
	f.entry.Events = nil // Stop the worker the fixture started.
	require.NoError(t, f.registry.Set(f.entry))
	require.Eventually(t, func() bool { return journalIdle(j) }, 3*time.Second, 5*time.Millisecond)
	f.entry.Events = []string{"chain.tip"}
	gate, opened := make(chan struct{}), make(chan struct{})
	var once sync.Once
	j.openDB = func(path string, now time.Time, limit uint64) (*eventDB, error) {
		once.Do(func() { close(opened) })
		<-gate
		return openEventDB(path, now, limit)
	}
	require.NoError(t, os.Mkdir(filepath.Join(f.dir, "sidecar-events"), 0700))
	require.NoError(t, f.registry.Set(f.entry)) // Starts the worker; it blocks opening.
	<-opened
	for i := uint32(1); i <= 3; i++ {
		j.RecordTip(i, testHash("t"))
	}
	f.entry.Events = nil
	require.NoError(t, f.registry.Set(f.entry))
	f.entry.Events = []string{"chain.tip"}
	require.NoError(t, f.registry.Set(f.entry))
	close(gate)
	require.Eventually(t, func() bool { return j.droppedN.Load() == 3 }, 3*time.Second, 5*time.Millisecond)
	waitForOpen(t, j)
}

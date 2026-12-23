package sidecar

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

// unreadableFirstOpen makes the journal's first open report LevelDB files that
// cannot be read at all, which is what takes the reset path.
func unreadableFirstOpen(j *Journal) {
	var once sync.Once
	real := j.openDB
	j.openDB = func(path string, now time.Time, limit uint64) (*eventDB, error) {
		fail := false
		once.Do(func() { fail = true })
		if fail {
			return nil, errJournalUnreadable
		}
		return real(path, now, limit)
	}
}

func seedJournal(t *testing.T, dir string, records map[uint64]string, next uint64) string {
	t.Helper()
	path := filepath.Join(dir, "sidecar-events")
	require.NoError(t, os.Mkdir(path, 0700))
	db, err := leveldb.OpenFile(path, nil)
	require.NoError(t, err)
	for seq, value := range records {
		require.NoError(t, db.Put(eventKey(seq), []byte(value), nil))
	}
	require.NoError(t, db.Put(nextEventKey, eventKey(next), nil))
	require.NoError(t, db.Close())
	return path
}

func tipRecord(seq uint64) string {
	return fmt.Sprintf(`{"seq":%d,"time":%d,"family":"chain.tip","data":{}}`, seq, time.Now().Unix())
}

// One bad record among good ones costs that record and nothing else: the good
// ones and the cursor survive, the journal is not set aside, the skip is
// counted and the sequence carries on.
func TestCorruptRecordSkippedGoodRecordsAndCursorKept(t *testing.T) {
	dir := t.TempDir()
	path := seedJournal(t, dir, map[uint64]string{
		1: "not json", 2: tipRecord(2), 3: "also not json", 4: tipRecord(4), 5: "last is bad", // head, middle and tail
	}, 6)
	var logs bytes.Buffer
	j := newJournal(dir, slog.New(slog.NewTextHandler(&logs, nil)))
	entry := DefaultEntry("demo", "http://127.0.0.1:1")
	entry.Events = []string{"chain.tip"}
	j.subscribe([]Entry{entry})
	t.Cleanup(j.close)
	waitForOpen(t, j)

	aside, err := filepath.Glob(path + ".corrupt-*")
	require.NoError(t, err)
	require.Empty(t, aside, "a bad record does not reset the journal")
	require.NotContains(t, logs.String(), "ERR_SIDECAR_JOURNAL_RESET")
	require.Contains(t, logs.String(), "ERR_SIDECAR_JOURNAL_SKIP")
	require.EqualValues(t, 2, j.droppedN.Load(), "the head record (pruned) and the tail record (found at open) are counted")

	query := eventQuery{after: 1, limit: 10}
	query.families[chainTip] = true
	page, _, expired, err := j.read(context.Background(), query)
	require.NoError(t, err)
	require.False(t, expired)
	require.Equal(t, uint64(2), page.Oldest)
	require.Len(t, page.Events, 2, "the good records 2 and 4 are served; 3 and 5 are skipped")
	require.Equal(t, []uint64{2, 4}, []uint64{page.Events[0].Seq, page.Events[1].Seq})
	require.Equal(t, uint64(5), page.Next, "the cursor reaches the last stored sequence")
	require.EqualValues(t, 4, page.Dropped, "the read adds the two bad records it passed")

	j.RecordTip(1, testHash("after"))
	waitForSeq(t, j, 6)
}

// LevelDB files that cannot be read at all still take the existing reset path.
func TestUnreadableFilesStillTakeResetPath(t *testing.T) {
	dir := t.TempDir()
	path := seedJournal(t, dir, map[uint64]string{1: tipRecord(1)}, 2)
	var logs bytes.Buffer
	j := newJournal(dir, slog.New(slog.NewTextHandler(&logs, nil)))
	unreadableFirstOpen(j)
	entry := DefaultEntry("demo", "http://127.0.0.1:1")
	entry.Events = []string{"chain.tip"}
	j.subscribe([]Entry{entry})
	t.Cleanup(j.close)
	waitForOpen(t, j)
	require.Contains(t, logs.String(), "ERR_SIDECAR_JOURNAL_RESET")
	aside, err := filepath.Glob(path + ".corrupt-*")
	require.NoError(t, err)
	require.Len(t, aside, 1)
}

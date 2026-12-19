package sidecar

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/stretchr/testify/require"
)

type testHash string

func (h testHash) String() string { return string(h) }

func TestNoEventsNoJournalOrWorker(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	c := r.EnableControl(dir, ":7000")
	t.Cleanup(c.Close)
	require.NoError(t, r.Load())
	c.journal.RecordEnvelope("topic", "signer", true, func() string {
		t.Fatal("disabled event evaluated its hash")
		return ""
	})
	c.journal.RecordTip(1, testHash("tip"))
	require.Nil(t, c.listener)
	require.True(t, journalIdle(c.journal))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestJournalEventFieldsAndFilteredCursor(t *testing.T) {
	f := eventControl(t, familyNames[:]...)
	_, err := os.Stat(filepath.Join(f.dir, "sidecar-events"))
	require.ErrorIs(t, err, os.ErrNotExist)
	j := f.journal
	j.RecordEnvelope("topic", "signer", true, func() string { return "hash" })
	j.RecordMessage("recipient", "message")
	j.RecordWatch("address", "funding", "spending")
	j.RecordOverlay("topic", testHash("overlay"), []uint32{0, 3})
	req := httptest.NewRequest(http.MethodGet, "/pay/private-value?token=secret", nil)
	req.Pattern = "GET /pay/{name}"
	j.RecordPayment(req, 123, "payment")
	j.RecordTip(12, testHash("tip"))
	j.RecordReorg(10, testHash("fork"), 4)

	// Observe pending writes before reading paginated results.
	waitForSeq(t, j, 7)
	want := []string{
		`{"topic":"topic","hash":"hash","signer":"signer","private":true}`,
		`{"recipient":"recipient","message_id":"message"}`,
		`{"address":"address","txid":"spending"}`,
		`{"topic":"topic","txid":"overlay","outputs":[0,3]}`,
		`{"route":"/pay/{name}","sats":123,"txid":"payment"}`,
		`{"height":12,"hash":"tip"}`,
		`{"height":10,"hash":"fork","depth":4}`,
	}
	var events []Event
	for i, query := range []string{"?limit=3", "?after=3&limit=4"} {
		w := f.request(t, query, uint64(i+1))
		require.Equal(t, http.StatusOK, w.Code)
		var page eventPage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		require.Equal(t, uint64(1), page.Oldest)
		require.Equal(t, []uint64{3, 7}[i], page.Next)
		events = append(events, page.Events...)
	}
	require.Len(t, events, len(want))
	for i, e := range events {
		require.Equal(t, uint64(i+1), e.Seq)
		require.Equal(t, familyNames[i], e.Family)
		require.JSONEq(t, want[i], string(e.Data))
		require.Positive(t, e.Time)
	}

	f.entry.Events = []string{"watch.tx"}
	require.NoError(t, f.registry.Set(f.entry))
	j.RecordMessage("unsubscribed", "never-stored")
	j.RecordWatch("addr", "tx8", "")
	waitForSeq(t, j, 8)
	w := f.request(t, "?after=7", 9)
	require.Equal(t, http.StatusOK, w.Code)
	var page eventPage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.Len(t, page.Events, 1)
	require.Equal(t, uint64(8), page.Next)
}

func waitForSeq(t *testing.T, j *Journal, seq uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	query := eventQuery{after: seq - 1, limit: 1}
	for {
		page, changed, expired, err := j.read(ctx, query)
		if err != errJournalOpening {
			require.NoError(t, err)
		}
		if !expired && page.Next == seq {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("journal did not reach sequence %d", seq)
		}
	}
}

func TestJournalRetentionAgeCountAndRestartSequence(t *testing.T) {
	f := eventControl(t, "chain.tip")
	j := f.journal
	j.mu.Lock()
	start := time.Unix(1710000000, 0)
	var clock atomic.Int64
	clock.Store(start.Unix())
	now := func() time.Time { return time.Unix(clock.Load(), 0) }
	j.now = now
	j.limit = 2
	j.mu.Unlock()
	for i := uint32(1); i <= 3; i++ {
		j.RecordTip(i, testHash("tip"))
	}
	waitForSeq(t, j, 3)
	w := f.request(t, "?after=0", 1)
	require.Equal(t, http.StatusGone, w.Code)
	require.Regexp(t, `^\{"status":"error","code":"ERR_SIDECAR_CURSOR_EXPIRED","oldest":2,"epoch":"[0-9a-f]{16}"\}`, w.Body.String())
	require.Equal(t, http.StatusOK, f.request(t, "?after=1", 2).Code)

	j.close()
	// The reopen prunes by age before reads and keeps the next sequence
	// even after the entire window has expired.
	clock.Store(start.Add(eventMaxAge).Unix())
	restarted := newJournal(f.dir, slog.Default())
	restarted.now = now
	restarted.tick = 10 * time.Millisecond
	restarted.subscribe([]Entry{f.entry})
	waitForOpen(t, restarted)
	f.journal = restarted
	w = f.request(t, "?after=2", 3)
	require.Equal(t, http.StatusGone, w.Code)
	require.Contains(t, w.Body.String(), `"oldest":4`)
	restarted.RecordTip(4, testHash("next"))
	waitForSeq(t, restarted, 4)

	clock.Store(start.Add(2 * eventMaxAge).Unix())
	require.Eventually(t, func() bool { // The ticker prunes the expired event.
		w = f.request(t, "?after=3", 4+uint64(time.Now().UnixNano()))
		return w.Code == http.StatusGone && strings.Contains(w.Body.String(), `"oldest":5`)
	}, 3*time.Second, 10*time.Millisecond)
}

func TestJournalFullQueueDropsWithoutBlockingSource(t *testing.T) {
	f := eventControl(t, "message.received")
	j := f.journal
	count := func() uint64 {
		return counters.Default.Operator().Families["sidecar_events_dropped"].Total
	}
	before := count()
	j.mu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range eventQueueCapacity + eventBatchLimit + 10 {
			j.RecordMessage("recipient", "message")
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		j.mu.Unlock()
		t.Fatal("event source waited for the writer")
	}
	dropped := count() - before
	// Invalidate the queued grants while the writer is still held so
	// closing this test fixture need not flush ten thousand disk writes.
	j.active.Store(nil)
	j.mu.Unlock()
	require.GreaterOrEqual(t, dropped, uint64(2))
}

func waitForOpen(t *testing.T, j *Journal) {
	t.Helper()
	require.Eventually(t, func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.db != nil
	}, 3*time.Second, 5*time.Millisecond)
}

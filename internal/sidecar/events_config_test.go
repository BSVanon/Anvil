package sidecar

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEventLimitsDefaultsEqualTheFixedOnes(t *testing.T) {
	max, retention, queue := DefaultEventLimits()
	require.EqualValues(t, 1000000, max)
	require.Equal(t, 7*24*time.Hour, retention)
	require.Equal(t, 10000, queue)
	j := newJournal(t.TempDir(), nil)
	require.Equal(t, max, j.limit)
	require.Equal(t, retention, j.maxAge)
	require.Equal(t, queue, j.queueCap)
	j.SetEventLimits(0, 0, 0)
	require.Equal(t, max, j.limit, "zero keeps the built-in value")
	require.Equal(t, retention, j.maxAge)
	require.Equal(t, queue, j.queueCap)
}

// sidecar.events_max bounds the stored count.
func TestEventLimitMaxTakesEffect(t *testing.T) {
	j, entry := grantedJournal(t, t.TempDir())
	j.SetEventLimits(3, 0, 0)
	j.subscribe([]Entry{entry})
	for i := uint32(1); i <= 5; i++ {
		j.RecordTip(i, testHash("tip"))
	}
	waitForSeq(t, j, 5)
	query := eventQuery{after: 0, limit: 10}
	query.families[chainTip] = true
	page, _, expired, err := j.read(context.Background(), query)
	require.NoError(t, err)
	require.True(t, expired, "events 1 and 2 were pruned by the count limit of 3")
	require.EqualValues(t, 3, page.Oldest)
}

// sidecar.events_retention_days bounds the age; the 7-day default keeps the
// same events at the same clock.
func TestEventRetentionDaysTakesEffect(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retention time.Duration
		oldest    uint64
	}{{"one day", 24 * time.Hour, 3}, {"default seven days", 0, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			j, entry := grantedJournal(t, t.TempDir())
			start := time.Unix(1710000000, 0)
			var clock atomic.Int64
			clock.Store(start.Unix())
			j.now = func() time.Time { return time.Unix(clock.Load(), 0) }
			j.tick = 10 * time.Millisecond
			j.SetEventLimits(0, tc.retention, 0)
			j.subscribe([]Entry{entry})
			j.RecordTip(1, testHash("a"))
			j.RecordTip(2, testHash("b"))
			waitForSeq(t, j, 2)
			clock.Add(int64((25 * time.Hour) / time.Second))
			query := eventQuery{after: 0, limit: 10}
			query.families[chainTip] = true
			require.Eventually(t, func() bool {
				page, _, _, err := j.read(context.Background(), query)
				return err == nil && page.Oldest == tc.oldest
			}, 3*time.Second, 10*time.Millisecond)
			if tc.oldest == 1 { // the default must not prune later either, within the tick
				time.Sleep(60 * time.Millisecond)
				page, _, _, err := j.read(context.Background(), query)
				require.NoError(t, err)
				require.EqualValues(t, 1, page.Oldest)
			}
		})
	}
}

// sidecar.events_queue sizes the writer queue.
func TestEventQueueTakesEffect(t *testing.T) {
	j, entry := grantedJournal(t, t.TempDir())
	j.SetEventLimits(0, 0, 7)
	j.subscribe([]Entry{entry})
	j.mu.Lock()
	require.Equal(t, 7, cap(j.queue))
	j.mu.Unlock()
	other, entry := grantedJournal(t, t.TempDir())
	other.subscribe([]Entry{entry})
	other.mu.Lock()
	require.Equal(t, 10000, cap(other.queue))
	other.mu.Unlock()
}

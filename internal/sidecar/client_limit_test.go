package sidecar

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func limitedEntry(rate, burst int) Entry {
	e := DefaultEntry("x", "http://127.0.0.1:1")
	e.ClientRatePerMin, e.ClientBurst = rate, burst
	return e
}

func TestClientLimitBurstRefillAndIsolation(t *testing.T) {
	var c clientLimits
	e := limitedEntry(60, 2) // one token a second, two at once
	now := time.Unix(1700000000, 0)
	require.True(t, c.allow(e, "id:a", now))
	require.True(t, c.allow(e, "id:a", now))
	require.False(t, c.allow(e, "id:a", now), "the third at once is over the burst")
	require.True(t, c.allow(e, "id:b", now), "another client has its own bucket")
	require.False(t, c.allow(e, "id:a", now.Add(900*time.Millisecond)))
	require.True(t, c.allow(e, "id:a", now.Add(1000*time.Millisecond)), "one token a second")
	require.False(t, c.allow(e, "id:a", now.Add(1000*time.Millisecond)))
}

func TestClientLimitDefaultIsUnlimitedAndKeepsNothing(t *testing.T) {
	var c clientLimits
	e := DefaultEntry("x", "http://127.0.0.1:1")
	for range 1000 {
		require.True(t, c.allow(e, "id:a", time.Now()))
	}
	require.Empty(t, c.entries)
	// A burst alone defaults to 10 when only the rate is set.
	require.Equal(t, 10, limitedEntry(60, 0).clientBurst())
}

func TestClientLimitResetsOnReplacementAndStaysBounded(t *testing.T) {
	var c clientLimits
	e := limitedEntry(60, 1)
	e.revision = "one"
	now := time.Unix(1700000000, 0)
	require.True(t, c.allow(e, "id:a", now))
	require.False(t, c.allow(e, "id:a", now))
	e.revision = "two"
	require.True(t, c.allow(e, "id:a", now), "a replaced entry starts with fresh buckets")
	for i := range 3 * maxClientBuckets {
		c.allow(e, fmt.Sprintf("ip:%d", i), now.Add(time.Duration(i)*time.Millisecond))
	}
	require.LessOrEqual(t, len(c.entries["x"].buckets), maxClientBuckets)
}

func clientGroupCount(r *Registry) int {
	r.clients.mu.Lock()
	defer r.clients.mu.Unlock()
	return len(r.clients.entries)
}

// An entry's buckets go with it when it is removed or replaced by one that no
// longer limits clients.
func TestClientBucketsFreedWhenEntryRemovedOrUnlimited(t *testing.T) {
	for _, how := range []string{"remove", "replace unlimited", "replace limited keeps"} {
		t.Run(how, func(t *testing.T) {
			r := New(t.TempDir(), nil)
			require.NoError(t, r.Add(limitedEntry(60, 2)))
			entry, _ := r.Get("x")
			for i := range 50 {
				require.True(t, r.AllowClient(entry, fmt.Sprintf("ip:%d", i)))
			}
			require.Equal(t, 1, clientGroupCount(r))
			switch how {
			case "remove":
				require.NoError(t, r.Remove("x"))
				require.Zero(t, clientGroupCount(r), "the removed entry's buckets are gone")
			case "replace unlimited":
				require.NoError(t, r.Set(DefaultEntry("x", "http://127.0.0.1:1")))
				require.Zero(t, clientGroupCount(r))
			default:
				replacement := limitedEntry(120, 2)
				require.NoError(t, r.Set(replacement))
				require.Equal(t, 1, clientGroupCount(r), "a still-limited entry keeps a group until its next request resets it")
			}
		})
	}
}

// Eviction is by recency in constant time: a client seen lately survives a
// full turnover of the table around it, and the table never exceeds its bound.
func TestClientEvictionIsLeastRecentlySeen(t *testing.T) {
	var c clientLimits
	e := limitedEntry(60, 1)
	e.revision = "r"
	now := time.Unix(1700000000, 0)
	require.True(t, c.allow(e, "victim", now))
	require.False(t, c.allow(e, "victim", now), "throttled")
	for i := range maxClientBuckets - 1 {
		c.allow(e, fmt.Sprintf("spray:%d", i), now)
	}
	require.False(t, c.allow(e, "victim", now), "after 4095 other clients the throttled client is still remembered")

	// The victim was just seen, so it is the newest: the next 4095 fresh keys
	// still leave it, and its next request is refused.
	for i := range maxClientBuckets - 1 {
		c.allow(e, fmt.Sprintf("more:%d", i), now)
	}
	require.False(t, c.allow(e, "victim", now))
	group := c.entries["x"]
	require.Equal(t, group.recent.Len(), len(group.buckets))
	require.LessOrEqual(t, group.recent.Len(), maxClientBuckets)
}

// The documented limit of eviction: once maxClientBuckets other clients have
// been seen since a throttled client's last request, its state is forgotten
// and it gets a fresh burst. Fewer than that, it does not.
func TestClientSprayNeedsTheFullCapToResetAThrottledClient(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fresh    int
		throttle bool
	}{{"one short of the cap", maxClientBuckets - 1, true}, {"the cap", maxClientBuckets, false}} {
		t.Run(tc.name, func(t *testing.T) {
			var c clientLimits
			e := limitedEntry(60, 1)
			e.revision = "r"
			now := time.Unix(1700000000, 0)
			require.True(t, c.allow(e, "victim", now))
			require.False(t, c.allow(e, "victim", now))
			for i := range tc.fresh {
				c.allow(e, fmt.Sprintf("spray:%d", i), now)
			}
			require.Equal(t, !tc.throttle, c.allow(e, "victim", now))
		})
	}
}

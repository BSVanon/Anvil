package capbox

import (
	"bytes"
	"testing"
)

func countHomeDeleteKeys(t *testing.T, h *harness) int {
	t.Helper()
	count := 0
	for _, kv := range h.dumpDB(t) {
		if bytes.HasPrefix(kv[0], []byte(prefixHomeDelete)) {
			count++
		}
	}
	return count
}

func deleteCycle(t *testing.T, h *harness, owner string) {
	t.Helper()
	queue, _ := h.create(t, owner, QueueOptions{})
	if err := h.store.Revoke(owner, queue.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.List(owner); err != nil { // purges the revoked queue
		t.Fatal(err)
	}
	feed, err := h.store.CreateFeed(owner, FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DeleteFeed(owner, feed.ID); err != nil {
		t.Fatal(err)
	}
}

// D6: with no home hook installed (backup homes off) a delete marker has no
// co-home to wait for and retires at once.
func TestDeleteMarkersRetireAtOnceWithoutHomeHook(t *testing.T) {
	h := newHarness(t, Options{MaxBoxesPerOwner: 2})
	h.store.SetFeeds(FeedOptions{MaxFeedsPerOwner: 2})
	owner := testOwner(t)
	for range 50 {
		deleteCycle(t, h, owner)
	}
	if got := countHomeDeleteKeys(t, h); got != 0 {
		t.Fatalf("delete marker keys after 50 cycles with homes off = %d, want 0", got)
	}
}

// D6: markers are still written while a home hook is installed.
func TestDeleteMarkersWrittenWithHomeHook(t *testing.T) {
	h := newHarness(t, Options{MaxBoxesPerOwner: 2})
	h.store.SetFeeds(FeedOptions{MaxFeedsPerOwner: 2})
	deletes := 0
	h.store.SetHomeHook(func(event HomeEvent) {
		if event.Setup != nil && event.Setup.Deleted {
			deletes++
		}
	})
	owner := testOwner(t)
	deleteCycle(t, h, owner)
	if got := countHomeDeleteKeys(t, h); got != 2 {
		t.Fatalf("delete marker keys with a home hook = %d, want 2", got)
	}
	if deletes != 2 {
		t.Fatalf("delete events = %d, want 2", deletes)
	}
}

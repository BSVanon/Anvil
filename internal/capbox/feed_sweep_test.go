package capbox

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// One feed whose leftovers cannot be purged must not stop the sweep: the
// other interrupted delete is finished, expired posts are still trimmed, and
// the failure is reported.
func TestFeedTrimFeedsContinuesPastAFailingPurge(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	stuck := h.newFeed(t, owner, FeedCreateOptions{})
	other := h.newFeed(t, owner, FeedCreateOptions{})
	aged := h.newFeed(t, owner, FeedCreateOptions{MaxAgeSeconds: ptr(int64(60))})
	h.post(t, owner, stuck.ID, "stuck-post")
	h.post(t, owner, other.ID, "other-post")
	h.post(t, owner, aged.ID, "aged-marker")
	h.store.testAfterFeedDeleteMark = func() error { return errors.New("stopped") }
	for _, id := range []string{stuck.ID, other.ID} {
		if err := h.store.DeleteFeed(owner, id); err == nil {
			t.Fatal("the stopped delete reported success")
		}
	}
	h.store.testAfterFeedDeleteMark = nil
	h.store.testFinishDeleteError = func(id string) error {
		if id == stuck.ID {
			return errors.New("disk trouble")
		}
		return nil
	}
	h.clock.Advance(2 * time.Minute)
	n, err := h.store.TrimFeeds()
	if err == nil || !strings.Contains(err.Error(), "disk trouble") {
		t.Fatalf("TrimFeeds error = %v, want the purge failure reported", err)
	}
	if n != 1 {
		t.Fatalf("TrimFeeds changed %d feeds, want 1 (the aged one)", n)
	}
	if left := feedKeys(h, t, other.ID); len(left) != 0 {
		t.Fatalf("the other interrupted delete was not finished: %v", left)
	}
	if left := feedKeys(h, t, aged.ID); containsPost(left) {
		t.Fatalf("the age sweep did not run: %v", left)
	}
	if len(feedKeys(h, t, stuck.ID)) == 0 {
		t.Fatal("setup: the failing feed's leftovers are gone")
	}
	h.store.testFinishDeleteError = nil
	if _, err := h.store.TrimFeeds(); err != nil {
		t.Fatalf("retry = %v", err)
	}
	if left := feedKeys(h, t, stuck.ID); len(left) != 0 {
		t.Fatalf("retry left keys: %v", left)
	}
}

func containsPost(keys []string) bool {
	for _, k := range keys {
		if strings.HasPrefix(k, prefixFeedPost) {
			return true
		}
	}
	return false
}

// Deleting one damaged post recounts the feed from the readable posts left,
// so the feed's counters and the node total stay exact.
func TestFeedDeletingADamagedPostRecountsTheCounters(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	a := h.post(t, owner, feed.ID, "aaaa")
	b := h.post(t, owner, feed.ID, "bbbbbb")
	c := h.post(t, owner, feed.ID, "cc")
	seq, ok := SeqAfter(b.ID)
	if !ok {
		t.Fatal("bad post id")
	}
	if err := h.store.db.Put(postKey(feed.ID, seq-1), []byte("not json"), nil); err != nil {
		t.Fatal(err)
	}
	if err := h.store.DeleteFeedPost(owner, feed.ID, b.ID); err != nil {
		t.Fatalf("delete damaged post: %v", err)
	}
	views, err := h.store.ListFeeds(owner)
	if err != nil || len(views) != 1 {
		t.Fatalf("list = %v, %v", views, err)
	}
	want := int64(len(a.Ciphertext) + len(c.Ciphertext))
	if views[0].StoredPosts != 2 || views[0].StoredBytes != want {
		t.Fatalf("counters = %d posts, %d bytes, want 2 and %d", views[0].StoredPosts, views[0].StoredBytes, want)
	}
	if got := feedTotal(t, h); got != want {
		t.Fatalf("node total = %d, want %d", got, want)
	}
}

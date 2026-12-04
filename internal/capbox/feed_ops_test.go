package capbox

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDeleteFeedRemovesEverything(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	_, secret := h.issue(t, owner, feed.ID)
	h.post(t, owner, feed.ID, "gone-marker")
	if err := h.store.DeleteFeed(owner, feed.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.store.FeedAuthorize(feed.ID, secret); !errors.Is(err, ErrRefused) {
		t.Fatalf("read after delete = %v", err)
	}
	for _, kv := range h.dumpDB(t) {
		k := string(kv[0])
		if strings.Contains(k, feed.ID) || bytes.Contains(kv[1], []byte("gone-marker")) {
			t.Fatalf("left behind: %s", k)
		}
	}
	if err := h.store.DeleteFeed(owner, feed.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v", err)
	}
}

func TestFeedWatchWakesOnPostAndDelete(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	wake, release := h.store.FeedWatch(feed.ID)
	defer release()
	select {
	case <-wake:
		t.Fatal("woke with no change")
	default:
	}
	h.post(t, owner, feed.ID, "x")
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("a post did not wake the watcher")
	}
	wake, release2 := h.store.FeedWatch(feed.ID)
	defer release2()
	if err := h.store.DeleteFeed(owner, feed.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("a delete did not wake the watcher")
	}
}

func TestFeedPostsDeleteOne(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	a := h.post(t, owner, feed.ID, "aaa")
	h.post(t, owner, feed.ID, "bbb")
	if err := h.store.DeleteFeedPost(owner, feed.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := h.read(t, feed.ID, 0); len(got) != 1 || got[0].Ciphertext != "bbb" {
		t.Fatalf("after delete = %+v", got)
	}
	if err := h.store.DeleteFeedPost(owner, feed.ID, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v", err)
	}
	if err := h.store.DeleteFeedPost(testOwner(t), feed.ID, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another owner's delete = %v", err)
	}
	if v, _ := h.store.ListFeeds(owner); v[0].StoredPosts != 1 || v[0].StoredBytes != 3 {
		t.Fatalf("counters after delete = %+v", v[0])
	}
}

func TestFeedReadPagesAreBounded(t *testing.T) {
	h := feedHarness(t, FeedOptions{ReadPageMaxPosts: 2})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	for _, body := range []string{"a", "b", "c"} {
		h.post(t, owner, feed.ID, body)
	}
	posts, more, err := h.store.FeedPosts(feed.ID, 0)
	if err != nil || len(posts) != 2 || !more {
		t.Fatalf("page = %d more=%v err=%v", len(posts), more, err)
	}
	next, _ := SeqAfter(posts[1].ID)
	posts, more, _ = h.store.FeedPosts(feed.ID, next)
	if len(posts) != 1 || more || posts[0].Ciphertext != "c" {
		t.Fatalf("second page = %+v more=%v", posts, more)
	}
}

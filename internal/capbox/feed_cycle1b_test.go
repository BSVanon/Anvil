package capbox

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestFeedStrangerCannotRevokeOrRotateAndSuspendedFeedMayRotate(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	member, secret := h.issue(t, owner, feed.ID)
	stranger := testOwner(t)
	if err := h.store.RevokeMember(stranger, feed.ID, member); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a stranger's revoke = %v", err)
	}
	if _, _, err := h.store.RotateMember(stranger, feed.ID, member); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a stranger's rotate = %v", err)
	}
	if err := h.store.FeedAuthorize(feed.ID, secret); err != nil {
		t.Fatalf("the member lost access to a stranger's call: %v", err)
	}
	if members, _ := h.store.ListMembers(owner, feed.ID); len(members) != 1 || members[0].PreviousValidTo != 0 {
		t.Fatalf("a stranger's rotate changed the member: %+v", members)
	}
	if err := h.store.SuspendBox(feed.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.store.RotateMember(owner, feed.ID, member); err != nil {
		t.Fatalf("rotate on a suspended feed = %v", err)
	}
	if _, _, err := h.store.IssueMember(owner, feed.ID); !errors.Is(err, ErrFeedSuspended) {
		t.Fatalf("issue on a suspended feed = %v", err)
	}
}

func TestFeedWatchLeavesNoEntryBehind(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	_, release := h.store.FeedWatch(feed.ID)
	if h.store.FeedWatchEntries() != 1 {
		t.Fatal("a waiter left no entry")
	}
	release()
	release()
	if n := h.store.FeedWatchEntries(); n != 0 {
		t.Fatalf("entries after release = %d", n)
	}
	wake, release := h.store.FeedWatch(feed.ID)
	h.post(t, owner, feed.ID, "x")
	<-wake
	release()
	if n := h.store.FeedWatchEntries(); n != 0 {
		t.Fatalf("entries after a post = %d", n)
	}
	wake, release = h.store.FeedWatch(feed.ID)
	if err := h.store.DeleteFeed(owner, feed.ID); err != nil {
		t.Fatal(err)
	}
	<-wake
	release()
	if n := h.store.FeedWatchEntries(); n != 0 {
		t.Fatalf("entries after a delete = %d", n)
	}
}

// Posts, trims, reads and a delete run in parallel (run with -race) and the
// counters end exact: each feed's counters match its posts and the node total
// is their sum.
func TestFeedConcurrentPostsTrimsReadsAndDeleteEndWithExactCounters(t *testing.T) {
	h := feedHarness(t, FeedOptions{MaxPostsPerFeed: 10})
	type slot struct {
		owner string
		feed  string
	}
	var slots []slot
	for i := 0; i < 3; i++ {
		owner := testOwner(t)
		for j := 0; j < 2; j++ {
			slots = append(slots, slot{owner, h.newFeed(t, owner, FeedCreateOptions{MaxPosts: ptr(5 + j)}).ID})
		}
	}
	doomed := slots[0]
	stop := make(chan struct{})
	var bg, posters sync.WaitGroup
	for _, sl := range slots {
		posters.Add(1)
		go func() {
			defer posters.Done()
			for i := 0; i < 40; i++ {
				_, err := h.store.PostToFeed(sl.owner, sl.feed, []byte(fmt.Sprintf("post-%d", i)))
				if err != nil && !errors.Is(err, ErrNotFound) {
					t.Errorf("post: %v", err)
					return
				}
			}
		}()
		bg.Add(1)
		go func() {
			defer bg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, _, err := h.store.FeedPosts(sl.feed, 0); err != nil && !errors.Is(err, ErrNotFound) {
					t.Errorf("read: %v", err)
					return
				}
			}
		}()
	}
	bg.Add(1)
	go func() {
		defer bg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := h.store.TrimFeeds(); err != nil {
				t.Errorf("trim: %v", err)
				return
			}
		}
	}()
	posters.Add(1)
	go func() {
		defer posters.Done()
		time.Sleep(5 * time.Millisecond)
		if err := h.store.DeleteFeed(doomed.owner, doomed.feed); err != nil && !errors.Is(err, ErrNotFound) {
			t.Errorf("delete: %v", err)
		}
	}()
	posters.Wait()
	close(stop)
	bg.Wait()
	if _, err := h.store.TrimFeeds(); err != nil {
		t.Fatal(err)
	}

	var sum int64
	for _, sl := range slots {
		if sl == doomed {
			if left := feedKeys(h, t, sl.feed); len(left) != 0 {
				t.Fatalf("deleted feed left keys: %v", left)
			}
			continue
		}
		posts := h.read(t, sl.feed, 0)
		var bytes int64
		for _, p := range posts {
			bytes += int64(len(p.Ciphertext))
		}
		views, _ := h.store.ListFeeds(sl.owner)
		for _, v := range views {
			if v.ID != sl.feed {
				continue
			}
			if v.StoredPosts != len(posts) || v.StoredBytes != bytes {
				t.Fatalf("feed counters = %d posts %d bytes, stored %d posts %d bytes", v.StoredPosts, v.StoredBytes, len(posts), bytes)
			}
		}
		sum += bytes
	}
	if got := feedTotal(t, h); got != sum {
		t.Fatalf("node total = %d, sum of feeds = %d", got, sum)
	}
}

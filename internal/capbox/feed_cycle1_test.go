package capbox

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func feedKeys(h *harness, t *testing.T, feedID string) []string {
	t.Helper()
	var out []string
	for _, kv := range h.dumpDB(t) {
		if strings.Contains(string(kv[0]), feedID) {
			out = append(out, string(kv[0]))
		}
	}
	return out
}

func feedTotal(t *testing.T, h *harness) int64 {
	t.Helper()
	total, err := h.store.FeedStoredBytes()
	if err != nil {
		t.Fatal(err)
	}
	return total
}

// Every refusal does the same two decodes and the same comparisons as a
// success, whatever the reason.
func TestFeedAuthorizeRefusalsCostTheSameWork(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	_, live := h.issue(t, owner, feed.ID)
	revokedMember, revoked := h.issue(t, owner, feed.ID)
	if err := h.store.RevokeMember(owner, feed.ID, revokedMember); err != nil {
		t.Fatal(err)
	}
	rotMember, rotOld := h.issue(t, owner, feed.ID)
	if _, _, err := h.store.RotateMember(owner, feed.ID, rotMember); err != nil {
		t.Fatal(err)
	}
	suspended := h.newFeed(t, owner, FeedCreateOptions{})
	_, suspendedSecret := h.issue(t, owner, suspended.ID)
	if err := h.store.SuspendBox(suspended.ID); err != nil {
		t.Fatal(err)
	}
	suspOwner := testOwner(t)
	ownerFeed := h.newFeed(t, suspOwner, FeedCreateOptions{})
	_, ownerSecret := h.issue(t, suspOwner, ownerFeed.ID)
	if err := h.store.SuspendOwner(suspOwner); err != nil {
		t.Fatal(err)
	}
	gone := h.newFeed(t, owner, FeedCreateOptions{})
	_, goneSecret := h.issue(t, owner, gone.ID)
	if err := h.store.DeleteFeed(owner, gone.ID); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(DefaultRotationGrace + time.Second)

	cases := []struct {
		name, id, secret string
		ok               bool
	}{
		{"live", feed.ID, live, true},
		{"unknown feed", strings.Repeat("ab", IDBytes), live, false},
		{"malformed id", "nope", live, false},
		{"wrong secret", feed.ID, "wrong", false},
		{"revoked", feed.ID, revoked, false},
		{"expired rotated", feed.ID, rotOld, false},
		{"suspended feed", suspended.ID, suspendedSecret, false},
		{"suspended owner", ownerFeed.ID, ownerSecret, false},
		{"deleted feed", gone.ID, goneSecret, false},
		{"queue id", mustQueue(t, h, owner), live, false},
	}
	for _, c := range cases {
		decodes, compares := 0, 0
		h.store.testAuthWork = func(w authorizationWork) {
			if w == authorizationDecode {
				decodes++
			} else {
				compares++
			}
		}
		err := h.store.FeedAuthorize(c.id, c.secret)
		h.store.testAuthWork = nil
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
		if decodes != 2 || compares != maxSecretsPerBox {
			t.Errorf("%s: %d decodes and %d comparisons, want 2 and %d", c.name, decodes, compares, maxSecretsPerBox)
		}
	}
}

func TestFeedStoreCapRefusesAndTotalStaysExact(t *testing.T) {
	h := feedHarness(t, FeedOptions{MaxStoreBytes: 10})
	owner := testOwner(t)
	a := h.newFeed(t, owner, FeedCreateOptions{})
	first := h.post(t, owner, a.ID, "aaaaaa")
	if _, err := h.store.PostToFeed(owner, a.ID, []byte("bbbbbb")); !errors.Is(err, ErrFeedStoreFull) {
		t.Fatalf("post past the cap = %v", err)
	}
	h.post(t, owner, a.ID, "bbbb")
	if _, err := h.store.PostToFeed(owner, a.ID, []byte("c")); !errors.Is(err, ErrFeedStoreFull) {
		t.Fatalf("post at the cap = %v", err)
	}
	if got := feedTotal(t, h); got != 10 {
		t.Fatalf("total = %d, want 10", got)
	}
	if v, _ := h.store.ListFeeds(owner); v[0].StoredPosts != 2 || v[0].StoredBytes != 10 {
		t.Fatalf("refused posts changed the feed: %+v", v[0])
	}
	// An unpost frees room.
	if err := h.store.DeleteFeedPost(owner, a.ID, first.ID); err != nil {
		t.Fatal(err)
	}
	if got := feedTotal(t, h); got != 4 {
		t.Fatalf("total after unpost = %d, want 4", got)
	}
	h.post(t, owner, a.ID, "dddddd")
	// Deleting a feed takes its bytes off.
	if err := h.store.DeleteFeed(owner, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := feedTotal(t, h); got != 0 {
		t.Fatalf("total after delete = %d, want 0", got)
	}
}

func TestFeedStoreCapAllowsAPostThatTrimsAsMuchAsItAdds(t *testing.T) {
	h := feedHarness(t, FeedOptions{MaxStoreBytes: 8})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{MaxPosts: ptr(1)})
	h.post(t, owner, feed.ID, "12345678")
	h.post(t, owner, feed.ID, "abcdefgh")
	if got := h.read(t, feed.ID, 0); len(got) != 1 || got[0].Ciphertext != "abcdefgh" {
		t.Fatalf("posts = %+v", got)
	}
	if got := feedTotal(t, h); got != 8 {
		t.Fatalf("total = %d, want 8", got)
	}
}

func TestFeedTotalFollowsAgeTrim(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{MaxAgeSeconds: ptr(int64(60))})
	h.post(t, owner, feed.ID, "xxxx")
	if got := feedTotal(t, h); got != 4 {
		t.Fatalf("total = %d, want 4", got)
	}
	h.clock.Advance(2 * time.Minute)
	if _, err := h.store.TrimFeeds(); err != nil {
		t.Fatal(err)
	}
	if got := feedTotal(t, h); got != 0 {
		t.Fatalf("total after trim = %d, want 0", got)
	}
}

func TestFeedLoweredStoreCapRefusesNewPostsAndKeepsStoredOnes(t *testing.T) {
	h := feedHarness(t, FeedOptions{MaxStoreBytes: 100})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	h.post(t, owner, feed.ID, strings.Repeat("a", 20))
	h.store.SetFeeds(FeedOptions{MaxStoreBytes: 10})
	if _, err := h.store.PostToFeed(owner, feed.ID, []byte("b")); !errors.Is(err, ErrFeedStoreFull) {
		t.Fatalf("post after lowering = %v", err)
	}
	if got := h.read(t, feed.ID, 0); len(got) != 1 {
		t.Fatalf("stored post was dropped: %+v", got)
	}
}

func TestFeedDeleteStoppedAfterTheFirstBatchLeavesNoKeyAfterTheSweep(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	_, secret := h.issue(t, owner, feed.ID)
	h.issue(t, owner, feed.ID)
	h.post(t, owner, feed.ID, "left-behind")
	h.store.testAfterFeedDeleteMark = func() error { return errors.New("stopped") }
	if err := h.store.DeleteFeed(owner, feed.ID); err == nil {
		t.Fatal("the stopped delete reported success")
	}
	h.store.testAfterFeedDeleteMark = nil
	if err := h.store.FeedAuthorize(feed.ID, secret); !errors.Is(err, ErrRefused) {
		t.Fatalf("a feed marked deleted still authorizes: %v", err)
	}
	if v, _ := h.store.ListFeeds(owner); len(v) != 0 {
		t.Fatalf("a feed marked deleted is still listed: %+v", v)
	}
	if len(feedKeys(h, t, feed.ID)) == 0 {
		t.Fatal("setup: the stopped delete left nothing for the sweep to finish")
	}
	if _, err := h.store.TrimFeeds(); err != nil {
		t.Fatal(err)
	}
	if left := feedKeys(h, t, feed.ID); len(left) != 0 {
		t.Fatalf("keys after the sweep: %v", left)
	}
	if got := feedTotal(t, h); got != 0 {
		t.Fatalf("total = %d, want 0", got)
	}
}

func TestFeedDeleteRetryFinishesAnInterruptedDelete(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	h.issue(t, owner, feed.ID)
	h.post(t, owner, feed.ID, "left-behind")
	h.store.testAfterFeedDeleteMark = func() error { return errors.New("stopped") }
	_ = h.store.DeleteFeed(owner, feed.ID)
	h.store.testAfterFeedDeleteMark = nil
	if err := h.store.DeleteFeed(testOwner(t), feed.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a stranger's retry = %v", err)
	}
	if len(feedKeys(h, t, feed.ID)) == 0 {
		t.Fatal("a stranger's retry removed keys")
	}
	if err := h.store.DeleteFeed(owner, feed.ID); err != nil {
		t.Fatalf("the owner's retry = %v", err)
	}
	if left := feedKeys(h, t, feed.ID); len(left) != 0 {
		t.Fatalf("keys after the retry: %v", left)
	}
}

func TestFeedLoweredSettingsApplyToExistingFeeds(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	for _, body := range []string{"p1", "p2", "p3"} {
		h.post(t, owner, feed.ID, body)
	}
	h.store.SetFeeds(FeedOptions{MaxPostsPerFeed: 2})
	h.post(t, owner, feed.ID, "p4")
	got := h.read(t, feed.ID, 0)
	if len(got) != 2 || got[0].Ciphertext != "p3" || got[1].Ciphertext != "p4" {
		t.Fatalf("after lowering max posts: %+v", got)
	}
	h.store.SetFeeds(FeedOptions{MaxPostAgeSeconds: 60})
	h.clock.Advance(2 * time.Minute)
	h.post(t, owner, feed.ID, "p5")
	if got := h.read(t, feed.ID, 0); len(got) != 1 || got[0].Ciphertext != "p5" {
		t.Fatalf("after lowering max age: %+v", got)
	}
	h.store.SetFeeds(FeedOptions{MaxBytesPerFeed: 10})
	if _, err := h.store.PostToFeed(owner, feed.ID, []byte(strings.Repeat("z", 11))); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("a post over the lowered byte limit = %v", err)
	}
	h.post(t, owner, feed.ID, strings.Repeat("y", 9))
	if got := h.read(t, feed.ID, 0); len(got) != 1 || len(got[0].Ciphertext) != 9 {
		t.Fatalf("after lowering max bytes: %+v", got)
	}
}

func TestFeedTrimSubtractsADamagedPostAndKeepsCountersExact(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	victim := h.post(t, owner, feed.ID, "victim-victim")
	h.post(t, owner, feed.ID, "aaaa")
	h.post(t, owner, feed.ID, "bbbb")
	seq, err := strconv.ParseUint(victim.ID, 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.db.Put(postKey(feed.ID, seq), []byte("not json"), nil); err != nil {
		t.Fatal(err)
	}
	if n, err := h.store.TrimFeeds(); err != nil || n != 1 {
		t.Fatalf("TrimFeeds = %d, %v", n, err)
	}
	v, _ := h.store.ListFeeds(owner)
	if v[0].StoredPosts != 2 || v[0].StoredBytes != 8 {
		t.Fatalf("counters after the trim = %+v", v[0])
	}
	if got := feedTotal(t, h); got != 8 {
		t.Fatalf("total = %d, want 8", got)
	}
}

func TestFeedTrimAppliesItsDeletesWhenTheCountIsAlreadyZero(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{MaxAgeSeconds: ptr(int64(60))})
	h.post(t, owner, feed.ID, "x1")
	h.post(t, owner, feed.ID, "x2")
	rec, _, err := h.store.getRecord(feed.ID)
	if err != nil {
		t.Fatal(err)
	}
	rec.Feed.Posts, rec.Feed.Bytes = 0, 0
	if err := h.store.putRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := h.store.db.Put([]byte(keyFeedTotal), []byte("0"), nil); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(2 * time.Minute)
	if n, err := h.store.TrimFeeds(); err != nil || n != 1 {
		t.Fatalf("TrimFeeds = %d, %v", n, err)
	}
	for _, key := range feedKeys(h, t, feed.ID) {
		if strings.HasPrefix(key, prefixFeedPost) {
			t.Fatalf("an expired post survived: %s", key)
		}
	}
}

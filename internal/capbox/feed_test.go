package capbox

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func feedHarness(t *testing.T, fo FeedOptions) *harness {
	t.Helper()
	h := newHarness(t, Options{})
	h.store.SetFeeds(fo)
	return h
}

func (h *harness) newFeed(t *testing.T, owner string, opts FeedCreateOptions) FeedView {
	t.Helper()
	v, err := h.store.CreateFeed(owner, opts)
	if err != nil {
		t.Fatalf("create feed: %v", err)
	}
	return v
}

func (h *harness) issue(t *testing.T, owner, feed string) (string, string) {
	t.Helper()
	m, s, err := h.store.IssueMember(owner, feed)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	return m, s
}

func (h *harness) post(t *testing.T, owner, feed, body string) FeedPost {
	t.Helper()
	p, err := h.store.PostToFeed(owner, feed, []byte(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	return p
}

func (h *harness) read(t *testing.T, feed string, from uint64) []FeedPost {
	t.Helper()
	posts, _, err := h.store.FeedPosts(feed, from)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return posts
}

func TestFeedsOffByDefault(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	if _, err := h.store.CreateFeed(owner, FeedCreateOptions{}); !errors.Is(err, ErrFeedsDisabled) {
		t.Fatalf("create with feeds off = %v", err)
	}
	if err := h.store.FeedAuthorize(dummyID, "x"); !errors.Is(err, ErrRefused) {
		t.Fatalf("authorize with feeds off = %v", err)
	}
}

func TestFeedPostReadOrderAndSince(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	// Two posts in the same instant keep distinct, ordered IDs.
	a := h.post(t, owner, feed.ID, "first")
	b := h.post(t, owner, feed.ID, "second")
	if a.ID >= b.ID {
		t.Fatalf("ids not ordered: %s %s", a.ID, b.ID)
	}
	h.clock.Advance(100 * time.Second)
	c := h.post(t, owner, feed.ID, "third")
	if got := h.read(t, feed.ID, 0); len(got) != 3 || got[0].Ciphertext != "first" || got[2].Ciphertext != "third" {
		t.Fatalf("all = %+v", got)
	}
	got := h.read(t, feed.ID, SeqSince(c.Time))
	if len(got) != 1 || got[0].Ciphertext != "third" {
		t.Fatalf("since = %+v", got)
	}
	if after, ok := SeqAfter(a.ID); !ok {
		t.Fatal("SeqAfter")
	} else if got := h.read(t, feed.ID, after); len(got) != 2 || got[0].Ciphertext != "second" {
		t.Fatalf("after = %+v", got)
	}
	for _, bad := range []string{"", "xyz", strings.ToUpper(a.ID), a.ID + "0"} {
		if _, ok := SeqAfter(bad); ok {
			t.Errorf("SeqAfter accepted %q", bad)
		}
	}
}

func TestFeedPostValidation(t *testing.T) {
	h := feedHarness(t, FeedOptions{MaxPostBytes: 16})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	if _, err := h.store.PostToFeed(owner, feed.ID, nil); !errors.Is(err, ErrBodyInvalid) {
		t.Fatalf("empty = %v", err)
	}
	if _, err := h.store.PostToFeed(owner, feed.ID, []byte{0xff, 0xfe}); !errors.Is(err, ErrBodyInvalid) {
		t.Fatalf("non-UTF-8 = %v", err)
	}
	if _, err := h.store.PostToFeed(owner, feed.ID, []byte(strings.Repeat("a", 17))); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("too large = %v", err)
	}
	if _, err := h.store.PostToFeed(testOwner(t), feed.ID, []byte("x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another owner's post = %v", err)
	}
}

func TestFeedRetentionTrims(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)

	byCount := h.newFeed(t, owner, FeedCreateOptions{MaxPosts: ptr(3)})
	for _, body := range []string{"a", "b", "c", "d", "e"} {
		h.post(t, owner, byCount.ID, body)
	}
	if got := h.read(t, byCount.ID, 0); len(got) != 3 || got[0].Ciphertext != "c" || got[2].Ciphertext != "e" {
		t.Fatalf("count trim = %+v", got)
	}

	byBytes := h.newFeed(t, owner, FeedCreateOptions{MaxBytes: ptr(int64(10))})
	for _, body := range []string{"1234", "5678", "abcd"} {
		h.post(t, owner, byBytes.ID, body)
	}
	if got := h.read(t, byBytes.ID, 0); len(got) != 2 || got[0].Ciphertext != "5678" {
		t.Fatalf("bytes trim = %+v", got)
	}
	if _, err := h.store.PostToFeed(owner, byBytes.ID, []byte("12345678901")); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("post over the feed byte cap = %v", err)
	}

	byAge := h.newFeed(t, owner, FeedCreateOptions{MaxAgeSeconds: ptr(int64(60))})
	h.post(t, owner, byAge.ID, "old")
	h.clock.Advance(30 * time.Second)
	h.post(t, owner, byAge.ID, "mid")
	h.clock.Advance(40 * time.Second)
	// "old" is 70s old: hidden from readers before any trim, then trimmed.
	if got := h.read(t, byAge.ID, 0); len(got) != 1 || got[0].Ciphertext != "mid" {
		t.Fatalf("age filter = %+v", got)
	}
	h.post(t, owner, byAge.ID, "new")
	if raw := h.dumpDB(t); bytes.Contains(flatten(raw), []byte(`"c":"old"`)) {
		t.Fatal("expired post still stored after a later post")
	}
	views, err := h.store.ListFeeds(owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		if v.ID == byAge.ID && v.StoredPosts != 2 {
			t.Fatalf("age-trimmed feed holds %d posts", v.StoredPosts)
		}
	}
}

func flatten(kv [][2][]byte) []byte {
	var out []byte
	for _, p := range kv {
		out = append(out, p[0]...)
		out = append(out, ' ')
		out = append(out, p[1]...)
		out = append(out, '\n')
	}
	return out
}

func TestFeedTrimFeedsSweepsAnIdleFeed(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{MaxAgeSeconds: ptr(int64(60))})
	h.post(t, owner, feed.ID, "stale-marker")
	h.clock.Advance(2 * time.Minute)
	if bytes.Contains(flatten(h.dumpDB(t)), []byte("stale-marker")) == false {
		t.Fatal("setup: post should still be stored")
	}
	if n, err := h.store.TrimFeeds(); err != nil || n != 1 {
		t.Fatalf("TrimFeeds = %d, %v", n, err)
	}
	if bytes.Contains(flatten(h.dumpDB(t)), []byte("stale-marker")) {
		t.Fatal("sweep left an expired post")
	}
}

func TestFeedMemberSecretsAreKeyedPerMember(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	memA, secA := h.issue(t, owner, feed.ID)
	_, secB := h.issue(t, owner, feed.ID)
	if secA == secB {
		t.Fatal("two members share a secret")
	}
	for _, s := range []string{secA, secB} {
		if err := h.store.FeedAuthorize(feed.ID, s); err != nil {
			t.Fatalf("authorize: %v", err)
		}
	}
	if err := h.store.RevokeMember(owner, feed.ID, memA); err != nil {
		t.Fatal(err)
	}
	if err := h.store.FeedAuthorize(feed.ID, secA); !errors.Is(err, ErrRefused) {
		t.Fatalf("revoked secret = %v", err)
	}
	if err := h.store.FeedAuthorize(feed.ID, secB); err != nil {
		t.Fatalf("other member after a revoke = %v", err)
	}
	if err := h.store.RevokeMember(owner, feed.ID, memA); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke = %v", err)
	}
	// Nothing in the database holds a secret.
	for _, s := range []string{secA, secB} {
		if bytes.Contains(flatten(h.dumpDB(t)), []byte(s)) {
			t.Fatal("a read secret is stored in clear")
		}
	}
}

func TestFeedRotationGraceThenRefused(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	mem, old := h.issue(t, owner, feed.ID)
	fresh, until, err := h.store.RotateMember(owner, feed.ID, mem)
	if err != nil {
		t.Fatal(err)
	}
	if want := h.clock.Now().Unix() + int64(DefaultRotationGrace.Seconds()); until != want {
		t.Fatalf("valid until %d, want %d", until, want)
	}
	h.clock.Advance(DefaultRotationGrace - time.Second)
	if err := h.store.FeedAuthorize(feed.ID, old); err != nil {
		t.Fatalf("old secret inside the grace window = %v", err)
	}
	h.clock.Advance(time.Second)
	if err := h.store.FeedAuthorize(feed.ID, old); !errors.Is(err, ErrRefused) {
		t.Fatalf("old secret after the grace window = %v", err)
	}
	if err := h.store.FeedAuthorize(feed.ID, fresh); err != nil {
		t.Fatalf("new secret = %v", err)
	}
	// Rotation is capped like a queue's.
	for i := 0; i < maxSecretsPerBox-1; i++ {
		if _, _, err := h.store.RotateMember(owner, feed.ID, mem); err != nil {
			t.Fatalf("rotation %d: %v", i, err)
		}
	}
	var limit *RotationLimitError
	if _, _, err := h.store.RotateMember(owner, feed.ID, mem); !errors.As(err, &limit) {
		t.Fatalf("rotation past the cap = %v", err)
	}
}

func TestFeedAuthorizeRefusesEveryBadCaseTheSame(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	_, secret := h.issue(t, owner, feed.ID)
	other := h.newFeed(t, owner, FeedCreateOptions{})
	cases := map[string][2]string{
		"unknown feed":   {strings.Repeat("ab", IDBytes), secret},
		"malformed id":   {"nope", secret},
		"wrong secret":   {feed.ID, "wrong"},
		"empty secret":   {feed.ID, ""},
		"other feed":     {other.ID, secret},
		"queue id":       {mustQueue(t, h, owner), secret},
		"uppercase id":   {strings.ToUpper(feed.ID), secret},
		"secret + extra": {feed.ID, secret + " "},
	}
	for name, c := range cases {
		if err := h.store.FeedAuthorize(c[0], c[1]); err != ErrRefused {
			t.Errorf("%s = %v, want ErrRefused", name, err)
		}
	}
}

func mustQueue(t *testing.T, h *harness, owner string) string {
	t.Helper()
	v, _ := h.create(t, owner, QueueOptions{})
	return v.ID
}

func TestFeedSuspensionRefusesReadsAndPostsAndKeepsPosts(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	_, secret := h.issue(t, owner, feed.ID)
	h.post(t, owner, feed.ID, "kept")
	for name, suspend := range map[string][2]func() error{
		"feed":  {func() error { return h.store.SuspendBox(feed.ID) }, func() error { return h.store.ResumeBox(feed.ID) }},
		"owner": {func() error { return h.store.SuspendOwner(owner) }, func() error { return h.store.ResumeOwner(owner) }},
	} {
		if err := suspend[0](); err != nil {
			t.Fatal(err)
		}
		if err := h.store.FeedAuthorize(feed.ID, secret); !errors.Is(err, ErrRefused) {
			t.Fatalf("%s suspended read = %v", name, err)
		}
		if _, err := h.store.PostToFeed(owner, feed.ID, []byte("x")); err == nil {
			t.Fatalf("%s suspended post accepted", name)
		}
		if got := h.read(t, feed.ID, 0); len(got) != 1 {
			t.Fatalf("%s suspension dropped stored posts", name)
		}
		if err := suspend[1](); err != nil {
			t.Fatal(err)
		}
		if err := h.store.FeedAuthorize(feed.ID, secret); err != nil {
			t.Fatalf("%s resumed read = %v", name, err)
		}
	}
}

func TestFeedQuotas(t *testing.T) {
	h := feedHarness(t, FeedOptions{MaxFeedsPerOwner: 2, MaxMembersPerFeed: 2})
	owner := testOwner(t)
	f1 := h.newFeed(t, owner, FeedCreateOptions{})
	h.newFeed(t, owner, FeedCreateOptions{})
	if _, err := h.store.CreateFeed(owner, FeedCreateOptions{}); !errors.Is(err, ErrFeedLimit) {
		t.Fatalf("third feed = %v", err)
	}
	// The queue box limit does not count feeds, and the feed limit does not
	// count queues.
	if _, _, err := h.store.Create(owner, QueueOptions{}); err != nil {
		t.Fatalf("queue beside feeds = %v", err)
	}
	h.issue(t, owner, f1.ID)
	h.issue(t, owner, f1.ID)
	if _, _, err := h.store.IssueMember(owner, f1.ID); !errors.Is(err, ErrMemberLimit) {
		t.Fatalf("third member = %v", err)
	}
	for _, bad := range []FeedCreateOptions{
		{MaxPosts: ptr(0)}, {MaxPosts: ptr(DefaultMaxPostsPerFeed + 1)},
		{MaxBytes: ptr(int64(0))}, {MaxBytes: ptr(int64(DefaultMaxBytesPerFeed) + 1)},
		{MaxAgeSeconds: ptr(int64(0))}, {MaxAgeSeconds: ptr(int64(DefaultMaxPostAgeSeconds) + 1)},
	} {
		if _, err := h.store.CreateFeed(testOwner(t), bad); !errors.Is(err, ErrInvalidOption) {
			t.Errorf("accepted %+v: %v", bad, err)
		}
	}
}

func TestFeedAndQueueRoutesStayApart(t *testing.T) {
	h := feedHarness(t, FeedOptions{})
	owner := testOwner(t)
	feed := h.newFeed(t, owner, FeedCreateOptions{})
	q, _ := h.create(t, owner, QueueOptions{})
	if err := h.store.Revoke(owner, feed.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("queue revoke on a feed = %v", err)
	}
	if _, _, err := h.store.Rotate(owner, feed.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("queue rotate on a feed = %v", err)
	}
	if _, err := h.store.Send(SendRequest{ID: feed.ID, Secret: "x", Body: []byte("x")}); !errors.Is(err, ErrRefused) {
		t.Fatalf("queue send to a feed = %v", err)
	}
	if list, err := h.store.List(owner); err != nil || len(list) != 1 || list[0].ID != q.ID {
		t.Fatalf("queue list = %+v, %v", list, err)
	}
	if _, err := h.store.PostToFeed(owner, q.ID, []byte("x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("feed post to a queue = %v", err)
	}
	if _, _, err := h.store.IssueMember(owner, q.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("member on a queue = %v", err)
	}
}

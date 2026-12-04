package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
)

// gatedWriter is a response writer whose writes pass `passes` times and then
// block, as a client that has stopped reading does. A write deadline set in
// the past ends the block with an error, as a real connection does.
type gatedWriter struct {
	hdr     http.Header
	mu      sync.Mutex
	passes  int
	text    strings.Builder
	gate    chan struct{}
	killed  chan struct{}
	blocked chan struct{}
	once    sync.Once
	oneBlk  sync.Once
}

func newGatedWriter(passes int) *gatedWriter {
	return &gatedWriter{hdr: http.Header{}, passes: passes, gate: make(chan struct{}),
		killed: make(chan struct{}), blocked: make(chan struct{})}
}

func (g *gatedWriter) Header() http.Header { return g.hdr }
func (g *gatedWriter) WriteHeader(int)     {}
func (g *gatedWriter) Flush()              {}

func (g *gatedWriter) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		g.once.Do(func() { close(g.killed) })
	}
	return nil
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	g.mu.Lock()
	if g.passes > 0 {
		g.passes--
		g.text.Write(p)
		g.mu.Unlock()
		return len(p), nil
	}
	g.mu.Unlock()
	g.oneBlk.Do(func() { close(g.blocked) })
	select {
	case <-g.gate:
		g.mu.Lock()
		g.text.Write(p)
		g.mu.Unlock()
		return len(p), nil
	case <-g.killed:
		return 0, errors.New("write deadline exceeded")
	}
}

func (g *gatedWriter) written() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.text.String()
}

// startBacklogStream runs the stream handler on a gated writer that stops
// reading after one write, and returns once it is blocked on the second.
func startBacklogStream(t *testing.T, f *feedRig, feed, secret string) (*gatedWriter, chan struct{}) {
	t.Helper()
	w := newGatedWriter(1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req := httptest.NewRequest(http.MethodGet, "/f/"+feed, nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.srv.serveFeedStream(w, req, f.store, feed, secret, 0)
	}()
	select {
	case <-w.blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("the stream never reached its blocked write")
	}
	return w, done
}

// A stream that is still sending its backlog to a slow reader ends within one
// second of a revoke, and no post made after the revoke reaches it.
func TestFeedStreamMidBacklogEndsWithinASecondOfARevoke(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{ReadPageMaxPosts: 2})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	member, secret := f.issue(t, owner, id)
	for _, body := range []string{"p1", "p2", "p3", "p4", "p5", "p6"} {
		f.post(t, owner, id, body)
	}
	w, done := startBacklogStream(t, f, id, secret)

	revoked := time.Now()
	if _, code := authPost(t, owner, f.ts.URL+"/feeds/revoke", map[string]any{"id": id, "member_id": member}); code != http.StatusOK {
		t.Fatalf("revoke = %d", code)
	}
	f.post(t, owner, id, "after-revoke")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the stream was still open a second after the revoke")
	}
	if took := time.Since(revoked); took > time.Second {
		t.Fatalf("the stream ended %s after the revoke", took)
	}
	if strings.Contains(w.written(), "after-revoke") {
		t.Fatal("a post made after the revoke reached the revoked reader")
	}
}

// The stream also stops when the slow reader catches up after the revoke: it
// sends nothing that was read after the revoke.
func TestFeedStreamMidBacklogSendsNothingNewAfterARevokeWhenTheReaderCatchesUp(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{ReadPageMaxPosts: 2})
	// The watcher is out of play: only the check before each page can stop it.
	feedStreamRecheck = time.Hour
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	member, secret := f.issue(t, owner, id)
	for _, body := range []string{"p1", "p2", "p3", "p4", "p5", "p6"} {
		f.post(t, owner, id, body)
	}
	w, done := startBacklogStream(t, f, id, secret)
	if _, code := authPost(t, owner, f.ts.URL+"/feeds/revoke", map[string]any{"id": id, "member_id": member}); code != http.StatusOK {
		t.Fatalf("revoke = %d", code)
	}
	f.post(t, owner, id, "after-revoke")
	close(w.gate)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream did not end after the reader caught up")
	}
	got := w.written()
	for _, banned := range []string{"after-revoke", "p3", "p4", "p5", "p6"} {
		if strings.Contains(got, banned) {
			t.Fatalf("the revoked reader received %q after the revoke: %q", banned, got)
		}
	}
}

// A revoke with no post after it ends an idle stream within one second, at
// the production recheck interval: the recheck did it, not a wake-up.
func TestFeedStreamIdleRevokeEndsWithinASecondWithNoPost(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	if feedStreamRecheck != feedStreamRecheckDefault {
		t.Fatalf("recheck = %s, not the production value", feedStreamRecheck)
	}
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	member, secret := f.issue(t, owner, id)
	s := f.stream(t, id, secret, nil)
	revoked := time.Now()
	if _, code := authPost(t, owner, f.ts.URL+"/feeds/revoke", map[string]any{"id": id, "member_id": member}); code != http.StatusOK {
		t.Fatalf("revoke = %d", code)
	}
	if !s.closesWithin(time.Second) {
		t.Fatal("an idle stream stayed open a second after the revoke")
	}
	if took := time.Since(revoked); took > time.Second {
		t.Fatalf("the stream ended %s after the revoke", took)
	}
}

func TestFeedStreamProductionRecheckIsAtMostOneSecond(t *testing.T) {
	if feedStreamRecheckDefault <= 0 || feedStreamRecheckDefault > time.Second {
		t.Fatalf("production recheck = %s, want at most 1s", feedStreamRecheckDefault)
	}
	if feedStreamRecheck != feedStreamRecheckDefault {
		t.Fatalf("the live recheck = %s, not the production value", feedStreamRecheck)
	}
}

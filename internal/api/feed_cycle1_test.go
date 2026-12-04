package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/messaging"
)

func streamStatus(t *testing.T, f *feedRig, feed, secret string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, f.ts.URL+"/f/"+feed, nil)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(queueSecretHeader, secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestFeedStreamsAreCappedPerMemberSecret(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)
	_, other := f.issue(t, owner, id)
	if feedMaxStreamsSecret != 4 || feedMaxStreamsClient != 64 {
		t.Fatalf("caps = %d per secret, %d per client", feedMaxStreamsSecret, feedMaxStreamsClient)
	}
	var open []*feedStream
	for i := 0; i < feedMaxStreamsSecret; i++ {
		open = append(open, f.stream(t, id, secret, nil))
	}
	if code := streamStatus(t, f, id, secret); code != http.StatusTooManyRequests {
		t.Fatalf("stream past the per-secret cap = %d", code)
	}
	// Another member's secret is not held back by the first member's streams.
	second := f.stream(t, id, other, nil)
	open[0].cancel()
	if !open[0].closesWithin(time.Second) {
		t.Fatal("a cancelled stream did not end")
	}
	deadline := time.Now().Add(2 * time.Second)
	for streamStatus(t, f, id, secret) != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("the per-secret slot was never released")
		}
		time.Sleep(20 * time.Millisecond)
	}
	second.cancel()
}

func TestFeedStreamsAreCappedPerClientAddress(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{})
	old := feedMaxStreamsClient
	feedMaxStreamsClient = 2
	t.Cleanup(func() { feedMaxStreamsClient = old })
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	var secrets []string
	for i := 0; i < 3; i++ {
		_, secret := f.issue(t, owner, id)
		secrets = append(secrets, secret)
	}
	a := f.stream(t, id, secrets[0], nil)
	f.stream(t, id, secrets[1], nil)
	if code := streamStatus(t, f, id, secrets[2]); code != http.StatusTooManyRequests {
		t.Fatalf("third stream from one address = %d", code)
	}
	a.cancel()
	deadline := time.Now().Add(2 * time.Second)
	for streamStatus(t, f, id, secrets[2]) != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("the per-client slot was never released")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFeedLeavesNoHubEntryAfterAStreamEndsOrTheFeedIsDeleted(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)
	s := f.stream(t, id, secret, nil)
	f.post(t, owner, id, "x")
	s.next(t, "data: ", 3*time.Second)
	s.cancel()
	if !s.closesWithin(time.Second) {
		t.Fatal("cancelled stream did not end")
	}
	waitHubEmpty(t, f)

	s = f.stream(t, id, secret, nil)
	authPost(t, owner, f.ts.URL+"/feeds/delete", map[string]any{"id": id})
	if !s.closesWithin(time.Second) {
		t.Fatal("a deleted feed's stream stayed open")
	}
	waitHubEmpty(t, f)
}

func waitHubEmpty(t *testing.T, f *feedRig) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for f.store.FeedWatchEntries() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("hub entries left behind: %d", f.store.FeedWatchEntries())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFeedCreateNeedsTheOwnerHomedHere(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil, func(*messaging.Store, string) MessagingPolicy {
		return MessagingPolicy{Home: stubHomeResolverAPI{state: messaging.Elsewhere}}
	})
	q.store.SetFeeds(capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	out, code := authPost(t, owner, q.ts.URL+"/feeds/create", map[string]any{})
	if code != http.StatusConflict || out["code"] != "ERR_OWNER_NOT_HOMED" {
		t.Fatalf("create while homed elsewhere = %d %v", code, out)
	}
}

func TestFeedPostPastTheNodeStoreCapIs429WithItsOwnCode(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{MaxStoreBytes: 10})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	f.post(t, owner, id, "aaaaaa")
	out, code := authPost(t, owner, f.ts.URL+"/feeds/post", map[string]any{"id": id, "ciphertext": "bbbbbb"})
	if code != http.StatusTooManyRequests || out["code"] != "ERR_FEED_STORE_FULL" || out["status"] != "error" {
		t.Fatalf("post past the cap = %d %v", code, out)
	}
	if out["description"] == nil || out["error"] == nil {
		t.Fatalf("the refusal is not shaped like ERR_NODE_STORE_FULL: %v", out)
	}
	_, secret := f.issue(t, owner, id)
	if got := f.read(t, id, secret, ""); got.code != http.StatusOK {
		t.Fatalf("read after a refused post = %d", got.code)
	}
}

func TestFeedStrangerIsRefusedOnRevokeAndRotateAndSuspendedFeedMayRotate(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	_, _, stranger := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	member, secret := f.issue(t, owner, id)
	for _, route := range []string{"/feeds/revoke", "/feeds/rotate"} {
		out, code := authPost(t, stranger, f.ts.URL+route, map[string]any{"id": id, "member_id": member})
		if code != http.StatusNotFound || out["code"] != "ERR_FEED_NOT_FOUND" {
			t.Fatalf("stranger on %s = %d %v", route, code, out)
		}
	}
	if got := f.read(t, id, secret, ""); got.code != http.StatusOK {
		t.Fatalf("the member lost access to a stranger's call: %d", got.code)
	}
	if a := f.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"box":"`+id+`"}`); a.code != http.StatusOK {
		t.Fatalf("suspend = %d", a.code)
	}
	out, code := authPost(t, owner, f.ts.URL+"/feeds/rotate", map[string]any{"id": id, "member_id": member})
	if code != http.StatusOK || out["secret"] == nil {
		t.Fatalf("rotate on a suspended feed = %d %v", code, out)
	}
}

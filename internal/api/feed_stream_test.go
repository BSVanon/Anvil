package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
)

func dataOf(t *testing.T, line string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &out); err != nil {
		t.Fatalf("bad frame %q: %v", line, err)
	}
	return out
}

func TestFeedStreamSendsBacklogThenLivePosts(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)
	f.post(t, owner, id, "backlog-one")
	f.post(t, owner, id, "backlog-two")

	s := f.stream(t, id, secret, nil)
	if got := s.resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("content type = %q", got)
	}
	if got := s.resp.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("X-Accel-Buffering = %q", got)
	}
	if got := s.resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("CORS origin = %q", got)
	}
	if d := dataOf(t, s.next(t, "data: ", 3*time.Second)); d["ciphertext"] != "backlog-one" {
		t.Fatalf("first frame = %v", d)
	}
	if d := dataOf(t, s.next(t, "data: ", 3*time.Second)); d["ciphertext"] != "backlog-two" {
		t.Fatalf("second frame = %v", d)
	}
	// Live: a post made now arrives without a poll.
	liveID := f.post(t, owner, id, "live-post")
	idLine := s.next(t, "id: ", 3*time.Second)
	if idLine != "id: "+liveID {
		t.Fatalf("live id line = %q, want id %s", idLine, liveID)
	}
	live := dataOf(t, s.next(t, "data: ", 3*time.Second))
	if live["ciphertext"] != "live-post" {
		t.Fatalf("live frame = %v", live)
	}
	// Frames carry no member information: only id, time and ciphertext.
	for k := range live {
		if k != "id" && k != "time" && k != "ciphertext" {
			t.Fatalf("frame carries an extra field %q", k)
		}
	}
	// The heartbeat keeps an idle stream alive.
	s.next(t, ": ping", 3*time.Second)
}

func TestFeedStreamStartsAfterSinceAndResumesWithLastEventID(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)
	first := f.post(t, owner, id, "p1")
	f.post(t, owner, id, "p2")
	f.clock.Advance(10 * time.Second)
	f.post(t, owner, id, "p3")

	s := f.stream(t, id, secret, map[string]string{"Last-Event-ID": first})
	if d := dataOf(t, s.next(t, "data: ", 3*time.Second)); d["ciphertext"] != "p2" {
		t.Fatalf("resume frame = %v", d)
	}
	if d := dataOf(t, s.next(t, "data: ", 3*time.Second)); d["ciphertext"] != "p3" {
		t.Fatalf("resume frame = %v", d)
	}
}

func TestFeedStreamIsDisconnectedWhenItsSecretIsRevoked(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	memA, secA := f.issue(t, owner, id)
	_, secB := f.issue(t, owner, id)
	a, b := f.stream(t, id, secA, nil), f.stream(t, id, secB, nil)
	f.post(t, owner, id, "before-revoke")
	a.next(t, "data: ", 3*time.Second)
	b.next(t, "data: ", 3*time.Second)

	revoked := time.Now()
	if _, code := authPost(t, owner, f.ts.URL+"/feeds/revoke", map[string]any{"id": id, "member_id": memA}); code != http.StatusOK {
		t.Fatalf("revoke = %d", code)
	}
	// A post made right after the revoke never reaches the revoked reader.
	f.post(t, owner, id, "after-revoke")
	if !a.closesWithin(time.Second) {
		t.Fatal("the revoked reader's stream stayed open past one second")
	}
	if time.Since(revoked) > time.Second {
		t.Fatalf("disconnect took %s", time.Since(revoked))
	}
	for {
		select {
		case line := <-a.lines:
			if strings.Contains(line, "after-revoke") {
				t.Fatal("the revoked reader received a post made after the revoke")
			}
			continue
		default:
		}
		break
	}
	// The other member's stream is untouched and still live.
	if d := dataOf(t, b.next(t, "data: ", 3*time.Second)); d["ciphertext"] != "after-revoke" {
		t.Fatalf("other member's frame = %v", d)
	}
	select {
	case <-b.Closed:
		t.Fatal("the other member's stream was closed")
	default:
	}
}

func TestFeedStreamOnARotatedSecretEndsAtExpiry(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	mem, old := f.issue(t, owner, id)
	out, _ := authPost(t, owner, f.ts.URL+"/feeds/rotate", map[string]any{"id": id, "member_id": mem})
	fresh, _ := out["secret"].(string)
	oldStream, newStream := f.stream(t, id, old, nil), f.stream(t, id, fresh, nil)

	f.clock.Advance(capbox.DefaultRotationGrace - time.Second)
	f.post(t, owner, id, "inside-grace")
	oldStream.next(t, "data: ", 3*time.Second)
	if oldStream.closesWithin(200 * time.Millisecond) {
		t.Fatal("the old secret's stream closed inside the grace window")
	}
	f.clock.Advance(time.Second)
	if !oldStream.closesWithin(time.Second) {
		t.Fatal("the old secret's stream stayed open after the grace window")
	}
	newStream.next(t, "data: ", 3*time.Second)
	select {
	case <-newStream.Closed:
		t.Fatal("the rotated-to secret's stream closed")
	default:
	}
}

func TestFeedStreamEndsWhenTheFeedIsDeletedOrSuspended(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)
	s := f.stream(t, id, secret, nil)
	if a := f.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"box":"`+id+`"}`); a.code != http.StatusOK {
		t.Fatalf("suspend = %d", a.code)
	}
	if !s.closesWithin(time.Second) {
		t.Fatal("a suspended feed's stream stayed open")
	}
	f.admin(t, http.MethodPost, "/admin/boxes/resume", `{"box":"`+id+`"}`)
	s = f.stream(t, id, secret, nil)
	authPost(t, owner, f.ts.URL+"/feeds/delete", map[string]any{"id": id})
	if !s.closesWithin(time.Second) {
		t.Fatal("a deleted feed's stream stayed open")
	}
}

func TestFeedStreamRefusesWithTheFixedAnswerAndBoundsStreams(t *testing.T) {
	f := newFastFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)

	req, _ := http.NewRequest(http.MethodGet, f.ts.URL+"/f/"+id, nil)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(queueSecretHeader, "wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("stream with a wrong secret = %d %v", resp.StatusCode, resp.Header)
	}

	old := feedMaxStreamsFeed
	feedMaxStreamsFeed = 1
	t.Cleanup(func() { feedMaxStreamsFeed = old })
	first := f.stream(t, id, secret, nil)
	req, _ = http.NewRequest(http.MethodGet, f.ts.URL+"/f/"+id, nil)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(queueSecretHeader, secret)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("second stream = %d", resp.StatusCode)
	}
	first.cancel()
	if !first.closesWithin(time.Second) {
		t.Fatal("cancelled stream did not end")
	}
	// The slot is released when a stream ends.
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err = http.DefaultClient.Do(req.Clone(req.Context()))
		if err != nil {
			t.Fatal(err)
		}
		code := resp.StatusCode
		resp.Body.Close()
		if code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot never released, last = %d", code)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

package api

import (
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/messaging"
)

// A null payment is the same as none.
func TestCanonicalSendAcceptsNullPayment(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	rs := newRecipients(t, 1)
	msg := batchBody(rs, idsFor("np", 1), "x")["message"].(map[string]any)
	response, body := callMessageHandler(t, srv.handleSendMessage, nestedSend(msg, map[string]any{"payment": nil}))
	if response.Code != http.StatusOK || body["status"] != "success" {
		t.Fatalf("null payment = %d %v", response.Code, body)
	}
}

func TestSendNullMessageIsRefused(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	response, body := callMessageHandler(t, srv.handleSendMessage, map[string]any{
		"message": nil, "recipient": newRecipients(t, 1)[0], "messageBox": "box", "body": "flat",
	})
	if response.Code != http.StatusBadRequest || body["code"] != "ERR_MESSAGE_REQUIRED" {
		t.Fatalf("null message = %d %v", response.Code, body)
	}
}

// The flat send pays the same per-address copy bucket, one token per send.
func TestFlatSendChargesTheCopyBucket(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	srv.messageCopyLimiter = NewRateLimiterWithBurst(messageCopyRate, messageCopyBurst, false, 1)
	rs := newRecipients(t, 1)
	send := func(i int) (int, map[string]any) {
		r, body := callMessageHandler(t, srv.handleSendMessage, map[string]string{
			"recipient": rs[0], "messageBox": "box", "body": fmt.Sprintf("m%d", i),
		})
		return r.Code, body
	}
	// The bucket refills at 30 a second while the loop runs, so allow a few
	// more than the burst before the first refusal.
	accepted := 0
	for i := 0; i < 3*messageCopyBurst; i++ {
		code, body := send(i)
		if code == http.StatusTooManyRequests {
			if body["code"] != "ERR_RATE_LIMITED" {
				t.Fatalf("refusal = %v", body)
			}
			break
		}
		if code != http.StatusOK {
			t.Fatalf("send %d = %d %v", i, code, body)
		}
		accepted++
	}
	if accepted < messageCopyBurst || accepted >= 2*messageCopyBurst {
		t.Fatalf("accepted %d flat sends before the bucket refused, want about the burst of %d", accepted, messageCopyBurst)
	}
}

// fakeForwarder reports a target for every recipient but delivers to nobody
// for the first failFor forwards, as a peer that drops between the check and
// the send does.
type fakeForwarder struct {
	mu      sync.Mutex
	failFor int
	calls   int
}

func (f *fakeForwarder) ForwardTargetCount(string) int { return 1 }

func (f *fakeForwarder) ForwardMessage(*messaging.Message) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls <= f.failFor {
		return 0
	}
	return 1
}

// A relay-only copy whose forward reaches nobody after the pre-check passed
// answers ERR_MESSAGE_UNDELIVERED; the batch's stored copy stays, and the same
// batch sent again finishes it without a second copy.
func TestCanonicalSendRetryFinishesAfterForwardReachedNobody(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	srv.messagingPolicy.ForwardCopyTTLSeconds = apiTTLPtr(0)
	fwd := &fakeForwarder{failFor: 1}
	srv.forwardOverride = fwd
	rs := newRecipients(t, 2)
	srv.messagingPolicy.Home = fixedStatesHomeResolver{
		homeRecipient: rs[0], unadvertisedState: messaging.Unadvertised, elsewhereRecipient: rs[1],
	}
	batch := batchBody(rs, idsFor("rt", 2), "x")

	response, body := callMessageHandler(t, srv.handleSendMessage, batch)
	if response.Code != http.StatusServiceUnavailable || body["code"] != "ERR_MESSAGE_UNDELIVERED" {
		t.Fatalf("first attempt = %d %v", response.Code, body)
	}
	if msgs, _ := srv.msgStore.List(rs[0], "box"); len(msgs) != 1 {
		t.Fatalf("the home copy should be stored after the commit, holds %d", len(msgs))
	}
	response, body = callMessageHandler(t, srv.handleSendMessage, batch)
	if response.Code != http.StatusOK || body["status"] != "success" {
		t.Fatalf("retry = %d %v", response.Code, body)
	}
	if msgs, _ := srv.msgStore.List(rs[0], "box"); len(msgs) != 1 {
		t.Fatalf("the retry stored a second copy: %d", len(msgs))
	}
	if fwd.calls != 2 {
		t.Fatalf("forward calls = %d, want 2 (one per attempt)", fwd.calls)
	}
}

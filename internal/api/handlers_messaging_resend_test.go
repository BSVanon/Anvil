package api

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
)

// recordingForwarder reaches one peer and keeps every message it forwards.
type recordingForwarder struct {
	mu   sync.Mutex
	sent []messaging.Message
}

func (f *recordingForwarder) ForwardTargetCount(string) int { return 1 }

func (f *recordingForwarder) ForwardMessage(m *messaging.Message) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, *m)
	return 1
}

// nextSecond waits until the clock's second has moved on, so a send made
// after it carries a later Timestamp than one made before it.
func nextSecond() {
	now := time.Now()
	time.Sleep(time.Until(time.Unix(now.Unix()+1, 0)) + 20*time.Millisecond)
}

// A stock client resends a message re-encrypted (same messageId, another
// body). Where this node keeps the copy only as a relay, the recipient may
// have acknowledged it at its home already, so the resend replaces the held
// copy and is forwarded, instead of being refused for as long as the relay
// copy lives. At the recipient's home the resend of a held message is still a
// duplicate, as at the canonical server.
func TestCanonicalResendReplacesRelayCopy(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	srv.messagingPolicy.ForwardCopyTTLSeconds = apiTTLPtr(3600)
	fwd := &recordingForwarder{}
	srv.forwardOverride = fwd
	rs := newRecipients(t, 3)
	home, elsewhere, unadvertised := rs[0], rs[1], rs[2]
	srv.messagingPolicy.Home = fixedStatesHomeResolver{
		homeRecipient: home, unadvertisedState: messaging.Unadvertised, elsewhereRecipient: elsewhere,
	}
	send := func(recipient, body string) (int, map[string]any) {
		r, out := callMessageHandler(t, srv.handleSendMessage, nestedSend(map[string]any{
			"recipient": recipient, "messageBox": "box", "messageId": "resent-id", "body": body,
		}))
		return r.Code, out
	}
	for _, r := range rs {
		if code, out := send(r, "first ciphertext"); code != http.StatusOK {
			t.Fatalf("first send to %s = %d %v", r[:8], code, out)
		}
	}
	nextSecond()
	for _, r := range []string{elsewhere, unadvertised} {
		code, out := send(r, "second ciphertext")
		if code != http.StatusOK {
			t.Fatalf("resend through a relay copy = %d %v; want 200", code, out)
		}
		held, _ := srv.msgStore.List(r, "box")
		if len(held) != 1 || held[0].Body != "second ciphertext" {
			t.Fatalf("relay holds %+v, want only the resend", held)
		}
		fwd.mu.Lock()
		last := fwd.sent[len(fwd.sent)-1]
		fwd.mu.Unlock()
		if last.Body != "second ciphertext" || last.Timestamp != held[0].Timestamp {
			t.Fatalf("forwarded %+v, want the resend with its own timestamp", last)
		}
	}
	if code, out := send(home, "second ciphertext"); code != http.StatusBadRequest || out["code"] != "ERR_DUPLICATE_MESSAGE" {
		t.Fatalf("resend of a held message at the home = %d %v; want ERR_DUPLICATE_MESSAGE", code, out)
	}
	// The identical resend still counts as delivered and forwards the held copy.
	if code, out := send(elsewhere, "second ciphertext"); code != http.StatusOK {
		t.Fatalf("identical resend = %d %v", code, out)
	}
}

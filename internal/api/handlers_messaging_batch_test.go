package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/messaging"
)

func TestSendMessageParsedInboxLimit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		toml   string
		status int
		code   string
	}{
		{name: "default", status: http.StatusTooManyRequests, code: "ERR_INBOX_QUOTA_EXCEEDED"},
		{name: "unlimited count", toml: "[messaging]\nmax_inbox_messages = 0\n", status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(tc.toml))
			if err != nil {
				t.Fatal(err)
			}
			m := cfg.Messaging
			srv, _ := messageHandlerServer(t, messaging.Options{
				TTLSeconds: m.TTLSeconds, MaxInboxMessages: m.MaxInboxMessages, MaxInboxBytes: m.MaxInboxBytes,
				MaxPairMessages: m.MaxPairMessages, MaxPairBytes: m.MaxPairBytes,
				MaxStoreMessages: m.MaxStoreMessages, MaxStoreBytes: m.MaxStoreBytes,
			})
			_, recipient, _ := newKeyWallet(t)
			for senderIndex := range 5 {
				_, sender, _ := newKeyWallet(t)
				for messageIndex := range 1000 {
					msg := &messaging.Message{
						MessageID: fmt.Sprintf("m-%d-%d", senderIndex, messageIndex),
						Sender:    sender, Recipient: recipient, MessageBox: fmt.Sprintf("box-%d", senderIndex), Body: "x",
					}
					if added, err := srv.msgStore.Deliver(msg, sender); err != nil || !added {
						t.Fatalf("fill inbox at %s = %v, %v", msg.MessageID, added, err)
					}
				}
			}
			response, body := callMessageHandler(t, srv.handleSendMessage, map[string]string{
				"recipient": recipient, "messageBox": "another-box", "body": "5001st",
			})
			if response.Code != tc.status || (tc.code != "" && body["code"] != tc.code) {
				t.Fatalf("5001st send = %d %v, want %d %q", response.Code, body, tc.status, tc.code)
			}
		})
	}
}

func batchBody(recipients []string, ids []string, body string) map[string]any {
	return nestedSend(map[string]any{
		"recipients": recipients, "messageBox": "box", "messageId": ids, "body": body,
	})
}

func idsFor(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s-%d", prefix, i)
	}
	return out
}

// A batch is all or none: a full inbox mid-batch refuses the whole batch with
// that recipient's code and stores nothing; once space frees, the same batch
// delivers to all, and sending it again is a success that adds no copy.
func TestCanonicalSendIsAllOrNone(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{MaxInboxMessages: 1})
	rs := newRecipients(t, 3)
	if r, body := callMessageHandler(t, srv.handleSendMessage, map[string]string{
		"recipient": rs[1], "messageBox": "box", "body": "fills the inbox",
	}); r.Code != 200 {
		t.Fatalf("setup = %d %v", r.Code, body)
	}
	response, body := callMessageHandler(t, srv.handleSendMessage, batchBody(rs, idsFor("p", 3), "x"))
	if response.Code != http.StatusTooManyRequests || body["code"] != "ERR_INBOX_QUOTA_EXCEEDED" {
		t.Fatalf("full inbox mid-batch = %d %v", response.Code, body)
	}
	if _, has := body["results"]; has {
		t.Fatal("a refused batch must not report delivered copies")
	}
	for _, i := range []int{0, 2} {
		if msgs, _ := srv.msgStore.List(rs[i], "box"); len(msgs) != 0 {
			t.Fatalf("recipient %d holds %d copies after a refused batch", i, len(msgs))
		}
	}

	held, _ := srv.msgStore.List(rs[1], "box")
	if _, err := srv.msgStore.Acknowledge(rs[1], []string{held[0].MessageID}); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		response, body = callMessageHandler(t, srv.handleSendMessage, batchBody(rs, idsFor("p", 3), "x"))
		if response.Code != http.StatusOK || body["status"] != "success" {
			t.Fatalf("attempt %d = %d %v", attempt, response.Code, body)
		}
	}
	for i, r := range rs {
		if msgs, _ := srv.msgStore.List(r, "box"); len(msgs) != 1 || msgs[0].MessageID != fmt.Sprintf("p-%d", i) {
			t.Fatalf("recipient %d holds %+v, want its one copy", i, msgs)
		}
	}
}

func TestCanonicalSendTwoIdenticalBatchesAtOnce(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	rs := newRecipients(t, 3)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, body := callMessageHandler(t, srv.handleSendMessage, batchBody(rs, idsFor("c", 3), "x")); r.Code != 200 {
				t.Errorf("batch = %d %v", r.Code, body)
			}
		}()
	}
	wg.Wait()
	for i, r := range rs {
		if msgs, _ := srv.msgStore.List(r, "box"); len(msgs) != 1 {
			t.Fatalf("recipient %d holds %d copies, want exactly 1", i, len(msgs))
		}
	}
}

func TestCanonicalSendExactlyOneHundredRecipients(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	rs := newRecipients(t, 100)
	response, body := callMessageHandler(t, srv.handleSendMessage, batchBody(rs, idsFor("h", 100), "x"))
	if response.Code != http.StatusOK {
		t.Fatalf("100 recipients = %d %v", response.Code, body)
	}
	if results, _ := body["results"].([]any); len(results) != 100 {
		t.Fatalf("results = %d, want 100", len(results))
	}
}

// A copy kept nowhere here (Elsewhere with forward_copy_ttl 0) needs a peer;
// with none the whole batch is refused and nothing is stored.
func TestCanonicalSendRelayOnlyWithoutPeersIsUndelivered(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	srv.messagingPolicy.ForwardCopyTTLSeconds = apiTTLPtr(0)
	rs := newRecipients(t, 2)
	srv.messagingPolicy.Home = fixedStatesHomeResolver{
		homeRecipient: "none", unadvertisedState: messaging.Unadvertised, elsewhereRecipient: rs[1],
	}
	response, body := callMessageHandler(t, srv.handleSendMessage, batchBody(rs, idsFor("u", 2), "x"))
	if response.Code != http.StatusServiceUnavailable || body["code"] != "ERR_MESSAGE_UNDELIVERED" {
		t.Fatalf("relay-only without peers = %d %v", response.Code, body)
	}
	for i, r := range rs {
		if msgs, _ := srv.msgStore.List(r, "box"); len(msgs) != 0 {
			t.Fatalf("recipient %d: the refused batch stored %d copies", i, len(msgs))
		}
	}
}

// The stock client attaches a payment with no outputs to every batch. It is
// ignored: the send succeeds and nothing of it is read.
func TestCanonicalSendIgnoresPayment(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	rs := newRecipients(t, 3)
	payment := map[string]any{"tx": []int{1, 2, 3}, "outputs": []any{}, "description": "x", "labels": []string{"a"}}
	response, body := callMessageHandler(t, srv.handleSendMessage,
		nestedSend(batchBody(rs, idsFor("pay", 3), "x")["message"].(map[string]any), map[string]any{"payment": payment}))
	if response.Code != http.StatusOK || body["status"] != "success" {
		t.Fatalf("batch with a payment = %d %v", response.Code, body)
	}
	for i, r := range rs {
		if msgs, _ := srv.msgStore.List(r, "box"); len(msgs) != 1 {
			t.Fatalf("recipient %d holds %d copies", i, len(msgs))
		}
	}
}

// Only an exact lowercase "message" key selects the nested body.
func TestSendDispatchUsesExactMessageKey(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	rs := newRecipients(t, 1)
	response, body := callMessageHandler(t, srv.handleSendMessage, map[string]any{
		"recipient": rs[0], "messageBox": "box", "body": "flat", "Message": map[string]any{"body": "stray"},
	})
	if response.Code != http.StatusOK || len(body) != 2 || body["messageId"] == nil {
		t.Fatalf("flat body with a stray Message key = %d %v", response.Code, body)
	}
	if msgs, _ := srv.msgStore.List(rs[0], "box"); len(msgs) != 1 || msgs[0].Body != "flat" {
		t.Fatalf("stored = %+v", msgs)
	}
}

func TestSendOversizedBodyIsTooLargeNotAParseError(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	huge := strings.Repeat("x", maxSendMessageBody+10)
	raw, _ := json.Marshal(map[string]any{"message": map[string]any{"recipient": "x", "body": huge}})
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	srv.handleSendMessage(rec, req)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusRequestEntityTooLarge || body["code"] != "ERR_MESSAGE_BODY_TOO_LARGE" {
		t.Fatalf("oversized = %d %v", rec.Code, body)
	}
}

// One token per copy against a per-address bucket: a full batch passes, the
// next batch from the same address is refused with the rate-limit answer.
func TestCanonicalSendChargesEveryCopy(t *testing.T) {
	srv, _ := messageHandlerServer(t, messaging.Options{})
	srv.messageCopyLimiter = NewRateLimiterWithBurst(messageCopyRate, messageCopyBurst, false, 1)
	rs := newRecipients(t, 100)
	if r, body := callMessageHandler(t, srv.handleSendMessage, batchBody(rs, idsFor("r", 100), "x")); r.Code != 200 {
		t.Fatalf("first full batch = %d %v", r.Code, body)
	}
	response, body := callMessageHandler(t, srv.handleSendMessage, batchBody(rs[:10], idsFor("s", 10), "x"))
	if response.Code != http.StatusTooManyRequests || body["code"] != "ERR_RATE_LIMITED" {
		t.Fatalf("second batch = %d %v", response.Code, body)
	}
	if msgs, _ := srv.msgStore.List(rs[0], "box"); len(msgs) != 1 {
		t.Fatalf("a rate-limited batch stored a copy: %d held", len(msgs))
	}
}

// waitFor polls cond until it holds, failing the test after five seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

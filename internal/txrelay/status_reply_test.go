package txrelay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Fix 8 item 5: every decision of the offline-recovery status detector,
// read directly (ReadStatusReply, BroadcasterClean) and, for a broadcaster,
// through one status-each request to a loopback endpoint answering the row's
// HTTP status and body (QueryStatusEachContext), which adds the 200 rule.
func TestStatusReplyDecisions(t *testing.T) {
	var mu sync.Mutex
	var current statusReplyCase
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		c := current
		mu.Unlock()
		want := "/v1/tx/" + replyTxID
		if c.kind == "bsv" {
			want = "/tx/" + replyTxID
		}
		if r.Method != http.MethodGet || r.URL.Path != want {
			t.Errorf("%s: unexpected request %s %s", c.name, r.Method, r.URL.Path)
		}
		code := c.code
		if code == 0 {
			code = http.StatusOK
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(c.body))
	}))
	t.Cleanup(server.Close)
	seenNames := map[string]bool{}
	for _, c := range statusReplyCases() {
		if seenNames[c.name] {
			t.Fatalf("duplicate case %s", c.name)
		}
		seenNames[c.name] = true
		t.Run(c.name, func(t *testing.T) {
			got := ReadStatusReply([]byte(c.body), replyTxID)
			if got.Mined != c.mined {
				t.Fatalf("ReadStatusReply Mined=%v, want %v (%+v)", got.Mined, c.mined, got)
			}
			if c.kind == "info" {
				if clean := got.Bound && !got.Mined; clean != c.clean {
					t.Fatalf("tx-info clean=%v, want %v (%+v)", clean, c.clean, got)
				}
				return
			}
			kind := BroadcasterARC
			if c.kind == "bsv" {
				kind = BroadcasterBSVBroadcaster
			}
			if c.code == 0 {
				if clean := got.BroadcasterClean(kind); clean != c.clean {
					t.Fatalf("BroadcasterClean=%v, want %v (%+v)", clean, c.clean, got)
				}
			}
			mu.Lock()
			current = c
			mu.Unlock()
			client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{{Kind: kind, URL: server.URL}})
			answers := client.QueryStatusEachContext(context.Background(), replyTxID)
			if len(answers) != 1 || answers[0] != (EndpointStatus{Mined: c.mined, Clean: c.clean}) {
				t.Fatalf("QueryStatusEachContext = %+v, want mined=%v clean=%v", answers, c.mined, c.clean)
			}
		})
	}
}

// The raw-text scan's words are each a mined status.
func TestRawMinedWordsAreMinedStatuses(t *testing.T) {
	for _, word := range rawMinedWords {
		if !minedStatus(word) {
			t.Fatalf("%s is not a mined status", word)
		}
	}
}

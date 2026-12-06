package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
)

func assertNoQueueDelivery(t *testing.T, q *queueRig, owner string) {
	t.Helper()
	stored, err := q.srv.msgStore.List(owner, capbox.DefaultMessageBox)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 0 {
		t.Fatalf("stored messages = %+v", stored)
	}
}

func queueSendRequest(id, quoteID, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/q/"+id, strings.NewReader(body))
	req.SetPathValue("id", id)
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set(queueQuoteHeader, quoteID)
	return req
}

// TestPaidQueueResumedBetweenWrapperAndHandlerIsRefused resumes a suspended
// paid queue after the payment wrapper has decided and before the send
// handler runs. The wrapper decides by the queue's mode, so it answers the
// fixed refusal itself and no payment-free send is admitted.
func TestPaidQueueResumedBetweenWrapperAndHandlerIsRefused(t *testing.T) {
	q, _ := paidQueueRig(t)
	_, owner, ownerWallet := newKeyWallet(t)
	id, _ := q.create(t, ownerWallet, map[string]any{"mode": capbox.ModePaid})
	quote := quoteQueue(t, q, id)
	quoteID, _ := quote["quote_id"].(string)
	if quoteID == "" {
		t.Fatalf("quote = %v", quote)
	}
	if err := q.store.SuspendBox(id); err != nil {
		t.Fatal(err)
	}
	send := q.srv.paidQueueSend(func(w http.ResponseWriter, r *http.Request) {
		if err := q.store.ResumeBox(id); err != nil {
			t.Error(err)
		}
		q.srv.handleQueueSend(w, r)
	})
	w := httptest.NewRecorder()
	send(w, queueSendRequest(id, quoteID, "no node fee"))
	if w.Code != http.StatusNotFound || w.Body.String() != queueRefusedBody {
		t.Fatalf("answer = %d %s, want the fixed refusal", w.Code, w.Body.String())
	}
	assertNoQueueDelivery(t, q, owner)
}

// TestPaidQueueSendNeedsTheGatesNodeFeeMark calls the send handler for a live
// paid queue with no payment gate in front of it: nothing marked the node fee
// verified, so the send is refused rather than treated as covered.
func TestPaidQueueSendNeedsTheGatesNodeFeeMark(t *testing.T) {
	q, _ := paidQueueRig(t)
	_, owner, ownerWallet := newKeyWallet(t)
	id, _ := q.create(t, ownerWallet, map[string]any{"mode": capbox.ModePaid})
	quote := quoteQueue(t, q, id)
	quoteID, _ := quote["quote_id"].(string)
	w := httptest.NewRecorder()
	q.srv.handleQueueSend(w, queueSendRequest(id, quoteID, "no gate"))
	answer := queueAnswer{code: w.Code, body: w.Body.Bytes()}
	answer.codeIs(t, http.StatusPaymentRequired, "ERR_PAYMENT_REQUIRED")
	assertNoQueueDelivery(t, q, owner)
}

// TestPaidQueueQuoteAnswersWhileKept presents quotes over HTTP with the
// default quote TTL: just after expiry an unused quote answers 410 and a used
// one 409; neither is reported unknown while its binding is kept.
func TestPaidQueueQuoteAnswersWhileKept(t *testing.T) {
	q, nodeScript := paidQueueRig(t)
	_, _, ownerWallet := newKeyWallet(t)
	id, _ := q.create(t, ownerWallet, map[string]any{"mode": capbox.ModePaid})
	expired := quoteQueue(t, q, id)["quote_id"].(string)
	used := quoteQueue(t, q, id)["quote_id"].(string)
	paid := q.send(t, id, "", "paid", map[string]string{
		queueQuoteHeader: used, HeaderBSVPayment: signedEFPaying(t, paidOut{nodeScript, 10}),
	})
	if paid.code != http.StatusOK {
		t.Fatalf("paid send = %d %s", paid.code, paid.body)
	}
	q.clock.Advance(capbox.DefaultTollQuoteTTL + time.Second)
	q.send(t, id, "", "late", map[string]string{
		queueQuoteHeader: expired, HeaderBSVPayment: signedEFPaying(t, paidOut{nodeScript, 10}),
	}).codeIs(t, http.StatusGone, "ERR_TOLL_QUOTE_EXPIRED")
	q.send(t, id, "", "again", map[string]string{
		queueQuoteHeader: used, HeaderBSVPayment: signedEFPaying(t, paidOut{nodeScript, 10}),
	}).codeIs(t, http.StatusConflict, "ERR_TOLL_QUOTE_USED")
}

// TestPaidQueueRotateRefusalIsDocumented checks the owner route and its
// documentation agree: rotating a paid queue answers 400
// ERR_INVALID_QUEUE_OPTION, and the route table says rotate is for
// capability-mode queues only, with that refusal.
func TestPaidQueueRotateRefusalIsDocumented(t *testing.T) {
	q, _ := paidQueueRig(t)
	_, _, ownerWallet := newKeyWallet(t)
	id, _ := q.create(t, ownerWallet, map[string]any{"mode": capbox.ModePaid})
	out, code := authPost(t, ownerWallet, q.ts.URL+"/queues/rotate", map[string]any{"id": id})
	if code != http.StatusBadRequest || out["code"] != "ERR_INVALID_QUEUE_OPTION" {
		t.Fatalf("paid rotate = %d %v", code, out)
	}
	// The route summary table and the owner-route table both list it.
	rows := apiReferenceLines(t, "| `/queues/rotate` |")
	if len(rows) < 2 {
		t.Fatalf("rotate rows = %d, want the summary and owner-route rows", len(rows))
	}
	for _, row := range rows {
		for _, phrase := range []string{"Capability-mode queues only", "paid queue", "`400 ERR_INVALID_QUEUE_OPTION`"} {
			if !strings.Contains(row, phrase) {
				t.Errorf("rotate row %q is missing %q", row, phrase)
			}
		}
	}
}

// TestTollQuoteRetentionIsDocumented checks the API reference states the one
// binding retention rule and the answer in each window.
func TestTollQuoteRetentionIsDocumented(t *testing.T) {
	raw, err := os.ReadFile("../../docs/API_REFERENCE.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.Join(strings.Fields(string(raw)), " ")
	for _, phrase := range []string{
		"is kept, used or not and across restarts, until `expires_at` plus one quote TTL",
		"`409 ERR_TOLL_QUOTE_USED` once it has admitted a send",
		"otherwise `410 ERR_TOLL_QUOTE_EXPIRED` from `expires_at` on",
		"`404 ERR_TOLL_QUOTE_INVALID` whether or not the deletion has run yet",
	} {
		if !strings.Contains(doc, phrase) {
			t.Errorf("API reference is missing %q", phrase)
		}
	}
}

func apiReferenceLines(t *testing.T, prefix string) []string {
	t.Helper()
	raw, err := os.ReadFile("../../docs/API_REFERENCE.md")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, prefix) {
			lines = append(lines, line)
		}
	}
	return lines
}

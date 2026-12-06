package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

func TestDirectRecoveryUsesOriginalPayeesAfterPriceChange(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	var posts atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return statusResponse(txid, "SEEN_ON_NETWORK", 0), nil
		}
		if posts.Add(1) == 1 {
			return statusResponse(txid, "STORED", 0), nil
		}
		return recoveryHTTPResponse(462, "inputs missing or spent"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: arc})
	var runs atomic.Int32
	first := serveDirectRecovery(pg, "/stats", ef, &runs)
	if first.Code != http.StatusServiceUnavailable || codeOf(t, first) != codePaymentSubmitUncertain {
		t.Fatalf("first answer = %d %s", first.Code, first.Body.String())
	}

	pg.priceSats = 200
	retried := serveDirectRecovery(pg, "/stats", ef, &runs)
	if retried.Code != http.StatusOK || runs.Load() != 1 || posts.Load() != 2 {
		t.Fatalf("price-changed retry = %d %s; runs=%d posts=%d", retried.Code, retried.Body.String(), runs.Load(), posts.Load())
	}

	fresh := buildSignedDirectPaymentTx(t, payee, 100)
	freshEF, err := fresh.EFHex()
	if err != nil {
		t.Fatal(err)
	}
	pg.recoveries.capacity = 0
	firstUse := serveDirectRecovery(pg, "/stats", freshEF, &runs)
	if firstUse.Code != http.StatusPaymentRequired || strings.TrimSpace(firstUse.Body.String()) != `{"error":"direct payment rejected"}` || firstUse.Header().Get("Retry-After") != "" {
		t.Fatalf("first use after price change = %d %s", firstUse.Code, firstUse.Body.String())
	}
}

func TestDirectQueuedKeepsExistingRefusalContract(t *testing.T) {
	txid := chainhash.DoubleHashH([]byte("queued direct payment"))
	err := checkARCAcceptance(&txrelay.ARCResponse{TxID: txid.String(), Status: "QUEUED"}, &txid)
	w := httptest.NewRecorder()
	(&PaymentGate{}).writePaymentRejection(w, httptest.NewRequest(http.MethodGet, "/stats", nil), err)
	var body struct {
		Code        string `json:"code"`
		Description string `json:"description"`
		Error       string `json:"error"`
	}
	if json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("queued refusal body = %s", w.Body.String())
	}
	want := "direct payment rejected: ARC acceptance is uncertain; ARC may still accept this transaction, so retry the same transaction rather than paying again"
	if w.Code != http.StatusServiceUnavailable || body.Code != codePaymentSubmitUncertain || body.Description != want || body.Error != want || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("queued refusal = %d %#v Retry-After=%q", w.Code, body, w.Header().Get("Retry-After"))
	}
}

func TestBRC121RecoveryUsesOriginalPriceAfterPriceChange(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	f.arc.answer("STORED", 0)
	first := f.serve(brc121Path, "10.0.0.1:1", headers)
	if first.Code != http.StatusServiceUnavailable || codeOf(t, first) != codeBRC121PaymentKept {
		t.Fatalf("first answer = %d %s", first.Code, first.Body.String())
	}

	f.pg.priceSats = 200
	f.arc.answer("SEEN_ON_NETWORK", 0)
	retried := f.serve(brc121Path, "10.0.0.1:1", headers)
	if retried.Code != http.StatusOK || !strings.Contains(retried.Body.String(), "node-coverage=100") || f.journaled() != 0 {
		t.Fatalf("price-changed retry = %d %s; journal=%d", retried.Code, retried.Body.String(), f.journaled())
	}
	if internalizes, _ := f.wallet.recorded(); internalizes != 1 {
		t.Fatalf("wallet internalized %d times, want 1", internalizes)
	}

	calls := f.arc.calls.Load()
	firstUse := f.serve(brc121Path, "10.0.0.1:1", f.payment(t, 100, brc121Pay{}))
	if firstUse.Code != http.StatusPaymentRequired || codeOf(t, firstUse) != codeBRC121Underpaid || firstUse.Header().Get("Retry-After") != "" || f.arc.calls.Load() != calls {
		t.Fatalf("first use after price change = %d %s; ARC calls=%d", firstUse.Code, firstUse.Body.String(), f.arc.calls.Load())
	}
}

func TestBRC121OnlyReplayClaimWinnerBindsJournal(t *testing.T) {
	f := newBRC121Fix(t, 100)
	headers := f.payment(t, 100, brc121Pay{})
	p := &brc121Payment{}
	if err := p.readBRC121BEEF(headers[headerBRC121Beef], 100); err != nil {
		t.Fatal(err)
	}
	claimed := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f.pg.brc121.afterClaim = func() {
		once.Do(func() {
			close(claimed)
			<-release
		})
	}

	firstDone := make(chan int, 1)
	go func() { firstDone <- f.serve("/stats", "10.0.0.1:1", headers).Code }()
	<-claimed
	collider := f.serve("/status", "10.0.0.2:1", headers)
	if collider.Code != http.StatusServiceUnavailable || codeOf(t, collider) != codeBRC121PaymentKept {
		t.Fatalf("collider = %d %s", collider.Code, collider.Body.String())
	}
	if f.pg.brc121.journal.has(p.txid.String()) {
		t.Fatal("the in-flight collider created the journal binding")
	}
	close(release)
	if code := <-firstDone; code != http.StatusOK {
		t.Fatalf("claim winner got %d", code)
	}

	retry := f.serve("/status", "10.0.0.2:1", headers)
	if retry.Code != http.StatusPaymentRequired || codeOf(t, retry) != codeBRC121Replayed {
		t.Fatalf("collider retry = %d %s", retry.Code, retry.Body.String())
	}
	if internalizes, _ := f.wallet.recorded(); internalizes != 1 {
		t.Fatalf("winner internalized %d times, want 1", internalizes)
	}
}

func TestBRC121JournalDeleteFailureLogsOnceAndCounts(t *testing.T) {
	f := newBRC121Fix(t, 100)
	var logs bytes.Buffer
	f.pg.brc121.logger = slog.New(slog.NewTextHandler(&logs, nil))
	f.pg.brc121.removeJournalEntry = func(string) (bool, error) {
		return false, errors.New("injected delete failure")
	}
	headers := f.payment(t, 100, brc121Pay{})
	p := &brc121Payment{}
	if err := p.readBRC121BEEF(headers[headerBRC121Beef], 100); err != nil {
		t.Fatal(err)
	}
	// The delete comes before service now: a failed delete refuses (503) and
	// the entry stays (spec S1).
	if w := f.serve(brc121Path, "10.0.0.1:1", headers); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed-delete payment = %d %s", w.Code, w.Body.String())
	}
	if !f.pg.brc121.journal.has(p.txid.String()) {
		t.Fatal("failed deletion removed the journal entry")
	}
	f.pg.brc121.drop(p.txid.String())

	if f.pg.brc121.counts.deleteFailures != 2 {
		t.Fatalf("delete failures = %d, want 2", f.pg.brc121.counts.deleteFailures)
	}
	if got := strings.Count(logs.String(), "BRC-121 journal delete failed"); got != 1 {
		t.Fatalf("delete warnings = %d, want 1: %s", got, logs.String())
	}
	if strings.Contains(logs.String(), headers[headerBRC121Beef]) {
		t.Fatal("delete warning logged payment bytes")
	}
	if got := f.pg.brc121Status()["journal_delete_failures"]; got != uint64(2) {
		t.Fatalf("status delete failures = %#v, want 2", got)
	}
}

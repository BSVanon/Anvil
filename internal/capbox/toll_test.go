package capbox

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// testTxID is the payment transaction ID the paid sends in these tests carry.
const testTxID = "abababababababababababababababababababababababababababababababab"

// tollItem is the n-th distinct BRC-29 key ID: "<prefix> <suffix>".
func tollItem(n int) []byte {
	prefix := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("prefix-%d", n)))
	suffix := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("suffix-%d", n)))
	return []byte(prefix + " " + suffix)
}

// tollDerived is the script the node derives for owner from the n-th item.
func tollDerived(t *testing.T, owner string, n int) []byte {
	t.Helper()
	script, err := deriveTollScript(owner, tollItem(n))
	if err != nil {
		t.Fatal(err)
	}
	return script
}

func paidTollOutput(script []byte, sats uint64) []PaidOutput {
	return []PaidOutput{{Index: 1, Script: script, Satoshis: sats}}
}

func paidTollQueue(t *testing.T, h *harness, owner string, scripts ...[]byte) (QueueView, string) {
	t.Helper()
	pool := newPool(t, h.store, owner)
	if len(scripts) > 0 {
		if _, err := h.store.PublishItems(owner, pool, scripts); err != nil {
			t.Fatal(err)
		}
	}
	view, secret, err := h.store.Create(owner, QueueOptions{
		Mode: ptr(ModePaid), TollSats: ptr(uint64(25)), TollPoolID: ptr(pool),
	})
	if err != nil || secret != "" {
		t.Fatalf("create paid toll queue: view=%+v secret=%q err=%v", view, secret, err)
	}
	return view, pool
}

func TestTollPoolAcceptsOnlyStandardScriptsOnceAttached(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, pool := paidTollQueue(t, h, owner, tollItem(1))
	if _, err := h.store.PublishItems(owner, pool, [][]byte{{0x51}}); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("junk publish to queue %s toll pool: %v", view.ID, err)
	}
	if _, err := h.store.PublishItems(owner, pool, [][]byte{tollItem(2)}); err != nil {
		t.Fatalf("standard script publish: %v", err)
	}

	poolWithJunk := newPool(t, h.store, owner)
	if _, err := h.store.PublishItems(owner, poolWithJunk, [][]byte{{0x51}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.store.Create(owner, QueueOptions{
		Mode: ptr(ModePaid), TollSats: ptr(uint64(1)), TollPoolID: ptr(poolWithJunk),
	}); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("attach pool containing junk: %v", err)
	}
	otherPool := newPool(t, h.store, testOwner(t))
	if _, _, err := h.store.Create(owner, QueueOptions{
		Mode: ptr(ModePaid), TollSats: ptr(uint64(1)), TollPoolID: ptr(otherPool),
	}); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("attach another owner's pool: %v", err)
	}
}

func TestNodePayeeScriptIsRefusedAtAttachPublishAndQuote(t *testing.T) {
	owner := testOwner(t)
	forbidden := tollItem(9)
	h := newHarness(t, Options{TollForbiddenScript: tollDerived(t, owner, 9)})

	attachPool := newPool(t, h.store, owner)
	if _, err := h.store.PublishItems(owner, attachPool, [][]byte{forbidden}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.store.Create(owner, QueueOptions{
		Mode: ptr(ModePaid), TollSats: ptr(uint64(25)), TollPoolID: ptr(attachPool),
	}); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("attach node payee script: %v", err)
	}

	view, pool := paidTollQueue(t, h, owner, tollItem(1))
	if _, err := h.store.PublishItems(owner, pool, [][]byte{forbidden}); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("publish node payee script: %v", err)
	}

	// Simulate a node payee configuration change after the queue attached.
	h.store.opts.TollForbiddenScript = tollDerived(t, owner, 1)
	if _, err := h.store.Quote(view.ID, "payer"); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("quote node payee script: %v", err)
	}
}

func TestPaidSendRequiresDistinctFeeAndTollOutputs(t *testing.T) {
	h := newHarness(t, Options{})
	view, _ := paidTollQueue(t, h, testOwner(t), tollItem(1))
	quote, err := h.store.Quote(view.ID, "payer")
	if err != nil {
		t.Fatal(err)
	}
	same := PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: quote.ID, Body: []byte("same output"), NodeFeeOutput: 0,
		PaidOutputs: []PaidOutput{{Index: 0, Script: quote.Script, Satoshis: 100}},
	}
	if _, err := h.store.SendPaid(same); !errors.Is(err, ErrTollUnpaid) || h.sink.count() != 0 {
		t.Fatalf("shared fee/toll output: err=%v delivered=%d", err, h.sink.count())
	}
	separate := same
	separate.Body = []byte("separate outputs")
	separate.PaidOutputs = append(separate.PaidOutputs,
		PaidOutput{Index: 1, Script: quote.Script, Satoshis: quote.TollSats})
	if _, err := h.store.SendPaid(separate); err != nil || h.sink.count() != 1 {
		t.Fatalf("separate fee/toll outputs: err=%v delivered=%d", err, h.sink.count())
	}
}

func TestTollQuotesAtomicallyBurnDistinctScripts(t *testing.T) {
	h := newHarness(t, Options{TollQuotesPerMinute: 1000, TollQuotesPerIPPerMinute: 1000})
	owner := testOwner(t)
	scripts := make([][]byte, 64)
	for i := range scripts {
		scripts[i] = tollItem(i)
	}
	view, pool := paidTollQueue(t, h, owner, scripts...)

	var wg sync.WaitGroup
	quotes := make(chan TollQuote, len(scripts))
	errs := make(chan error, len(scripts))
	for i := range scripts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			quote, err := h.store.Quote(view.ID, fmt.Sprintf("client-%d", i))
			if err != nil {
				errs <- err
				return
			}
			quotes <- quote
		}(i)
	}
	wg.Wait()
	close(quotes)
	close(errs)
	for err := range errs {
		t.Errorf("quote: %v", err)
	}
	seenQuotes, seenScripts := map[string]bool{}, map[string]bool{}
	for quote := range quotes {
		if seenQuotes[quote.ID] || seenScripts[string(quote.Script)] {
			t.Fatalf("duplicate quote or script: %+v", quote)
		}
		seenQuotes[quote.ID], seenScripts[string(quote.Script)] = true, true
	}
	if len(seenQuotes) != len(scripts) {
		t.Fatalf("quotes = %d, want %d", len(seenQuotes), len(scripts))
	}
	detail, err := h.store.PoolItems(owner, pool)
	if err != nil || detail.Items != 0 {
		t.Fatalf("pool after quotes = %+v, %v", detail, err)
	}
	if _, err := h.store.Quote(view.ID, "empty"); !errors.Is(err, ErrTollPoolEmpty) {
		t.Fatalf("empty pool quote: %v", err)
	}
	if err := h.store.SetFallback(owner, pool, tollItem(99)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Quote(view.ID, "fallback"); !errors.Is(err, ErrTollPoolEmpty) {
		t.Fatalf("toll quote used reusable fallback: %v", err)
	}
}

func TestQuoteBindingExpiresAndStoresNoClient(t *testing.T) {
	h := newHarness(t, Options{TollQuoteTTL: 5 * time.Second})
	owner := testOwner(t)
	view, _ := paidTollQueue(t, h, owner, tollItem(1))
	quote, err := h.store.Quote(view.ID, "private-client-address")
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range h.dumpDB(t) {
		if bytes.Contains(kv[0], []byte("private-client-address")) || bytes.Contains(kv[1], []byte("private-client-address")) {
			t.Fatal("quote persisted its client limiter key")
		}
	}
	h.clock.Advance(5 * time.Second)
	_, err = h.store.SendPaid(PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: quote.ID, Body: []byte("late"), PaidOutputs: paidTollOutput(quote.Script, 25),
	})
	if !errors.Is(err, ErrQuoteExpired) || h.sink.count() != 0 {
		t.Fatalf("expired send: err=%v delivered=%d", err, h.sink.count())
	}
}

func TestPaidSendChecksExactTollScriptAndAmount(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, _ := paidTollQueue(t, h, owner, tollItem(1), tollItem(2), tollItem(3))

	under, _ := h.store.Quote(view.ID, "under")
	if _, err := h.store.SendPaid(PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: under.ID, Body: []byte("under"), PaidOutputs: paidTollOutput(under.Script, 24),
	}); !errors.Is(err, ErrTollUnpaid) {
		t.Fatalf("underpaid: %v", err)
	}
	wrong, _ := h.store.Quote(view.ID, "wrong")
	if _, err := h.store.SendPaid(PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: wrong.ID, Body: []byte("wrong"), PaidOutputs: paidTollOutput(tollDerived(t, owner, 99), 25),
	}); !errors.Is(err, ErrTollUnpaid) {
		t.Fatalf("wrong script: %v", err)
	}
	valid, _ := h.store.Quote(view.ID, "valid")
	receipt, err := h.store.SendPaid(PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: valid.ID, Body: []byte("paid"), PaidOutputs: paidTollOutput(valid.Script, 26),
	})
	if err != nil || receipt.MessageID == "" || h.sink.count() != 1 {
		t.Fatalf("valid send: receipt=%+v err=%v delivered=%d", receipt, err, h.sink.count())
	}
	if _, err := h.store.SendPaid(PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: valid.ID, Body: []byte("replay"), PaidOutputs: paidTollOutput(valid.Script, 26),
	}); !errors.Is(err, ErrQuoteUsed) || h.sink.count() != 1 {
		t.Fatalf("quote replay: err=%v delivered=%d", err, h.sink.count())
	}
}

func TestQuoteKeepsItsQuotedAmountWhenOwnerChangesQueue(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, _ := paidTollQueue(t, h, owner, tollItem(1))
	quote, err := h.store.Quote(view.ID, "payer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Update(owner, view.ID, QueueOptions{TollSats: ptr(uint64(10))}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SendPaid(PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: quote.ID, Body: []byte("old quote"),
		PaidOutputs: paidTollOutput(quote.Script, 10),
	}); !errors.Is(err, ErrTollUnpaid) {
		t.Fatalf("lower current toll changed old quote: %v", err)
	}
	if _, err := h.store.SendPaid(PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: quote.ID, Body: []byte("old quote paid"),
		PaidOutputs: paidTollOutput(quote.Script, 25),
	}); err != nil {
		t.Fatalf("quoted amount paid: %v", err)
	}
}

func TestConcurrentPaidSendsSpendQuoteOnce(t *testing.T) {
	h := newHarness(t, Options{})
	view, _ := paidTollQueue(t, h, testOwner(t), tollItem(1))
	quote, err := h.store.Quote(view.ID, "one")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 64)
	for i := 0; i < cap(results); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := h.store.SendPaid(PaidSendRequest{TxID: testTxID,
				ID: view.ID, QuoteID: quote.ID, Body: []byte("once"),
				PaidOutputs: paidTollOutput(quote.Script, quote.TollSats),
			})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		} else if !errors.Is(err, ErrQuoteUsed) {
			t.Errorf("losing send: %v", err)
		}
	}
	if accepted != 1 || h.sink.count() != 1 {
		t.Fatalf("accepted=%d delivered=%d", accepted, h.sink.count())
	}
}

func TestPaidTollQueueHonorsQueueOwnerAndPoolSuspension(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, pool := paidTollQueue(t, h, owner, tollItem(1))
	if err := h.store.SuspendBox(view.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Quote(view.ID, "box-suspended"); !errors.Is(err, ErrRefused) {
		t.Fatalf("quote while queue suspended: %v", err)
	}
	if err := h.store.ResumeBox(view.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SuspendPool(pool); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Quote(view.ID, "pool-suspended"); !errors.Is(err, ErrTollPoolEmpty) {
		t.Fatalf("quote while pool suspended: %v", err)
	}
	if err := h.store.ResumePool(pool); err != nil {
		t.Fatal(err)
	}
	quote, err := h.store.Quote(view.ID, "live")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SuspendOwner(owner); err != nil {
		t.Fatal(err)
	}
	req := PaidSendRequest{TxID: testTxID, ID: view.ID, QuoteID: quote.ID, Body: []byte("hello"), PaidOutputs: paidTollOutput(quote.Script, quote.TollSats)}
	if _, err := h.store.SendPaid(req); !errors.Is(err, ErrRefused) {
		t.Fatalf("send while owner suspended: %v", err)
	}
	if err := h.store.ResumeOwner(owner); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SendPaid(req); err != nil {
		t.Fatalf("same quote after resume: %v", err)
	}
}

func TestTollQuoteLimitsApplyPerQueueAndClient(t *testing.T) {
	h := newHarness(t, Options{TollQuotesPerMinute: 2, TollQuotesPerIPPerMinute: 1})
	view, _ := paidTollQueue(t, h, testOwner(t), tollItem(1), tollItem(2), tollItem(3))
	if _, err := h.store.Quote(view.ID, "same"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Quote(view.ID, "same"); !errors.Is(err, ErrQuoteLimited) {
		t.Fatalf("client limit: %v", err)
	}
	if _, err := h.store.Quote(view.ID, "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Quote(view.ID, "third"); !errors.Is(err, ErrQuoteLimited) {
		t.Fatalf("queue limit: %v", err)
	}
}

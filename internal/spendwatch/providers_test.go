package spendwatch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// alwaysVerified is a stub Verifier for tests (in watch_test.go) whose
// focus is caching or poll-dispatch mechanics, not verification semantics.
func alwaysVerified(context.Context, string, string) error { return nil }

// resolveTxSource is a minimal TransactionSource over a fixed map.
type resolveTxSource struct {
	txs map[string]*transaction.Transaction
}

func (s resolveTxSource) Tx(_ context.Context, txid string) (*transaction.Transaction, error) {
	if tx, ok := s.txs[txid]; ok {
		return tx, nil
	}
	return nil, errors.New("not found")
}

// genuineSpend returns an OP_TRUE-locked source output and a transaction
// that genuinely spends it — the simplest script-valid pair — plus a
// TransactionSource serving both, for proving resolve (providers.go) only
// ever reports a spend that actually verifies.
func genuineSpend() (sourceTx, spendTx *transaction.Transaction, src resolveTxSource) {
	sourceTx = transaction.NewTransaction()
	sourceTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
	spendTx = transaction.NewTransaction()
	spendTx.AddInput(&transaction.TransactionInput{
		SourceTXID: sourceTx.TxID(), SourceTxOutIndex: 0,
		UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
	})
	spendTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
	txs := map[string]*transaction.Transaction{
		sourceTx.TxID().String(): sourceTx, spendTx.TxID().String(): spendTx,
	}
	return sourceTx, spendTx, resolveTxSource{txs: txs}
}

// wocSpentServer serves the built-in WhatsOnChain-shaped reply resolve's
// fallback path (no Providers configured) parses: a 404 when spender is
// empty, else a 200 naming spender with status.
func wocSpentServer(t *testing.T, spender, status string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if spender == "" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("Not Found"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"txid":"` + spender + `","vin":0,"status":"` + status + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestResolveRequiresVerificationBeforeCheckReportsSpent(t *testing.T) {
	source, spend, src := genuineSpend()
	outpoint := source.TxID().String() + "_0"

	t.Run("hostile claim is refused, never reported spent", func(t *testing.T) {
		url := wocSpentServer(t, strings.Repeat("a", 64), "confirmed")
		w := New(Config{WoCBase: url, RequestGap: time.Microsecond, Verifier: ScriptVerifier(src)})
		spent, _, err := w.Check(context.Background(), outpoint)
		if err == nil || spent {
			t.Fatalf("got spent=%v err=%v, want an error and never spent=true", spent, err)
		}
	})

	t.Run("genuine spend verifies", func(t *testing.T) {
		url := wocSpentServer(t, spend.TxID().String(), "confirmed")
		w := New(Config{WoCBase: url, RequestGap: time.Microsecond, Verifier: ScriptVerifier(src)})
		got, by, err := w.Check(context.Background(), outpoint)
		if err != nil || !got || by != spend.TxID().String() {
			t.Fatalf("got spent=%v by=%q err=%v, want the genuine spend verified", got, by, err)
		}
	})
}

func TestResolveRequiresVerificationForThePollLoop(t *testing.T) {
	source, spend, src := genuineSpend()
	outpoint := source.TxID().String() + "_0"

	t.Run("hostile claim is never dispatched", func(t *testing.T) {
		url := wocSpentServer(t, strings.Repeat("a", 64), "confirmed")
		w := New(Config{WoCBase: url, RequestGap: time.Millisecond, PollInterval: 10 * time.Millisecond, Verifier: ScriptVerifier(src)})
		var spends spendLog
		w.OnSpent("a", spends.add)
		if err := w.Watch(outpoint, "a"); err != nil {
			t.Fatal(err)
		}
		runWatcher(t, w)
		time.Sleep(100 * time.Millisecond)
		if got := spends.all(); len(got) != 0 {
			t.Fatalf("hostile claim was dispatched: %v", got)
		}
	})

	t.Run("genuine spend is dispatched", func(t *testing.T) {
		url := wocSpentServer(t, spend.TxID().String(), "confirmed")
		w := New(Config{WoCBase: url, RequestGap: time.Millisecond, PollInterval: 10 * time.Millisecond, Verifier: ScriptVerifier(src)})
		var spends spendLog
		w.OnSpent("a", spends.add)
		if err := w.Watch(outpoint, "a"); err != nil {
			t.Fatal(err)
		}
		runWatcher(t, w)
		deadline := time.Now().Add(2 * time.Second)
		for len(spends.all()) == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := spends.all(); len(got) == 0 || got[0] != outpoint+">"+spend.TxID().String() {
			t.Fatalf("genuine poll spend not reported: %v", got)
		}
	})
}

// TestResolveFailsClosedWithNoVerifierConfigured proves a provider's
// "spent" is unusable with no Verifier at all — the fail-closed default —
// regardless of whether the claim happens to be genuine.
func TestResolveFailsClosedWithNoVerifierConfigured(t *testing.T) {
	_, spend, _ := genuineSpend()
	url := wocSpentServer(t, spend.TxID().String(), "confirmed")
	w := New(Config{WoCBase: url, RequestGap: time.Microsecond})
	spent, _, err := w.Check(context.Background(), txA+"_0")
	if err == nil || spent {
		t.Fatalf("got spent=%v err=%v, want an error and never spent=true with no verifier configured", spent, err)
	}
}

// bananaBlocksSpentBody and bitailsUnspentBody match internal/txsource's
// real reply shapes (see its providers_http.go), so these tests exercise
// resolve through the exact same configured-Providers path production
// wiring uses.
func bananaBlocksSpentBody(spender string) string {
	return `{"spent":true,"spentTxid":"` + spender + `","spendScope":"confirmed"}`
}

const bitailsUnspentBody = `{"status":"exists","spent":false}`

// newStubProviders builds a *txsource.Providers configured for Bitails and
// BananaBlocks, each pointed at its own stub server, in that order — an
// order chosen so a second opinion (always the next name in order) lands
// on BananaBlocks, the one of the two that can actually name a spender.
func newStubProviders(t *testing.T, bitailsHandler, bananaHandler http.HandlerFunc) (*txsource.Providers, []string) {
	t.Helper()
	bitailsSrv := httptest.NewServer(bitailsHandler)
	t.Cleanup(bitailsSrv.Close)
	bananaSrv := httptest.NewServer(bananaHandler)
	t.Cleanup(bananaSrv.Close)
	order := []string{txsource.Bitails, txsource.BananaBlocks}
	providers, err := txsource.NewProviders(order, txsource.URLOverrides{Bitails: bitailsSrv.URL, BananaBlocks: bananaSrv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return providers, order
}

func jsonHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

// TestResolveTriesTheNextConfiguredProviderInOrder proves a provider with
// nothing usable (Bitails' permanently-ambiguous "unknown") is skipped in
// favor of the next configured provider, which answers with the genuine,
// verifiable spend.
func TestResolveTriesTheNextConfiguredProviderInOrder(t *testing.T) {
	source, spend, src := genuineSpend()
	outpoint := source.TxID().String() + "_0"

	providers, order := newStubProviders(t,
		jsonHandler(`{"status":"unknown"}`),
		jsonHandler(bananaBlocksSpentBody(spend.TxID().String())),
	)
	w := New(Config{Verifier: ScriptVerifier(src)})
	w.SetProviders(providers, order)

	got, by, err := w.Check(context.Background(), outpoint)
	if err != nil || !got || by != spend.TxID().String() {
		t.Fatalf("got spent=%v by=%q err=%v, want the second provider's genuine spend", got, by, err)
	}
}

// TestResolveSecondOpinionOverridesAnUnspentFirstAnswer proves a usable
// "unspent" from the first provider still gets exactly one second opinion,
// and that a verified spend from it wins.
func TestResolveSecondOpinionOverridesAnUnspentFirstAnswer(t *testing.T) {
	source, spend, src := genuineSpend()
	outpoint := source.TxID().String() + "_0"

	bananaCalls := 0
	providers, order := newStubProviders(t,
		jsonHandler(bitailsUnspentBody),
		func(w http.ResponseWriter, r *http.Request) {
			bananaCalls++
			jsonHandler(bananaBlocksSpentBody(spend.TxID().String()))(w, r)
		},
	)
	w := New(Config{Verifier: ScriptVerifier(src)})
	w.SetProviders(providers, order)

	got, by, err := w.Check(context.Background(), outpoint)
	if err != nil || !got || by != spend.TxID().String() {
		t.Fatalf("got spent=%v by=%q err=%v, want the second opinion's verified spend to override", got, by, err)
	}
	if bananaCalls != 1 {
		t.Fatalf("a second opinion must ask exactly once, got %d calls", bananaCalls)
	}
}

// TestResolveSecondOpinionAgreeingLeavesUnspentStandingUncounted proves a
// second opinion that itself has nothing usable (agrees, in effect) leaves
// the first unspent answer standing, and is not counted as skipped — that
// counter is specifically for a gate/pacing refusal.
func TestResolveSecondOpinionAgreeingLeavesUnspentStandingUncounted(t *testing.T) {
	source, _, src := genuineSpend()
	outpoint := source.TxID().String() + "_0"

	providers, order := newStubProviders(t, jsonHandler(bitailsUnspentBody), jsonHandler(`{"spent":false}`))
	w := New(Config{Verifier: ScriptVerifier(src)})
	w.SetProviders(providers, order)

	before := w.SecondOpinionsSkipped()
	spent, _, err := w.Check(context.Background(), outpoint)
	if err != nil || spent {
		t.Fatalf("got spent=%v err=%v, want unspent", spent, err)
	}
	if got := w.SecondOpinionsSkipped(); got != before {
		t.Fatalf("SecondOpinionsSkipped = %d, want unchanged at %d", got, before)
	}
}

// TestResolveSecondOpinionSkippedForPacingIsCounted proves a second
// opinion refused by its provider's own gate (not asked, not answered) is
// counted distinctly from one that was asked and had nothing usable.
func TestResolveSecondOpinionSkippedForPacingIsCounted(t *testing.T) {
	source, _, src := genuineSpend()
	outpoint := source.TxID().String() + "_0"

	bananaCalls := 0
	providers, order := newStubProviders(t,
		jsonHandler(bitailsUnspentBody),
		func(w http.ResponseWriter, r *http.Request) { bananaCalls++; w.WriteHeader(http.StatusTooManyRequests) },
	)
	// Prime BananaBlocks' gate into a long cool-down, as a 429 from some
	// earlier, unrelated call elsewhere in the process would (the same
	// gate every other txsource caller for that provider shares).
	if _, _, _, err := providers.SpentStatus(txsource.BananaBlocks, strings.Repeat("1", 64), 0); err == nil {
		t.Fatal("expected the priming call to fail")
	}

	w := New(Config{Verifier: ScriptVerifier(src)})
	w.SetProviders(providers, order)

	before := w.SecondOpinionsSkipped()
	spent, _, err := w.Check(context.Background(), outpoint)
	if err != nil || spent {
		t.Fatalf("got spent=%v err=%v, want the first provider's unspent answer to stand", spent, err)
	}
	if got := w.SecondOpinionsSkipped(); got != before+1 {
		t.Fatalf("SecondOpinionsSkipped = %d, want %d", got, before+1)
	}
	if bananaCalls != 1 {
		t.Fatalf("a gated second opinion must be refused before any HTTP call reaches it again: %d calls", bananaCalls)
	}
}

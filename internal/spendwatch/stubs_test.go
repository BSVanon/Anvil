package spendwatch

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// stubAnswer is how a stub provider answers a spent-status request about
// txid:vout: an HTTP status and a body in that provider's reply shape.
type stubAnswer func(provider, txid string, vout uint32) (int, string)

// answerUnspent is each provider's "unspent" reply. WhatsOnChain answers
// 404; BananaBlocks and Bitails answer 200 echoing the outpoint, in the
// shapes of internal/txsource/testdata's live captures.
func answerUnspent(provider, txid string, vout uint32) (int, string) {
	switch provider {
	case txsource.WhatsOnChain:
		return http.StatusNotFound, `{"error":"not found"}`
	case txsource.BananaBlocks:
		return http.StatusOK, fmt.Sprintf(`{"spent":false,"txid":"%s","vout":%d}`, txid, vout)
	default:
		return http.StatusOK, fmt.Sprintf(`{"txid":"%s","index":%d,"status":"exists","spent":false}`, txid, vout)
	}
}

// answerSpentBy is each provider's "spent by spender" reply: WhatsOnChain
// in woc.go's test shape, BananaBlocks in its live capture's shape.
// Bitails cannot name a spend; it answers its "unknown".
func answerSpentBy(spender string) stubAnswer {
	return func(provider, txid string, vout uint32) (int, string) {
		switch provider {
		case txsource.WhatsOnChain:
			return http.StatusOK, `{"txid":"` + spender + `","vin":0,"status":"confirmed"}`
		case txsource.BananaBlocks:
			return http.StatusOK, fmt.Sprintf(`{"spent":true,"spentTxid":"%s","txid":"%s","vout":%d,"spendScope":"confirmed"}`, spender, txid, vout)
		default:
			return http.StatusOK, fmt.Sprintf(`{"txid":"%s","index":%d,"status":"unknown"}`, txid, vout)
		}
	}
}

// answerStatus answers every request with code and an error body.
func answerStatus(code int) stubAnswer {
	return func(string, string, uint32) (int, string) { return code, `{"error":"stub"}` }
}

// providerStub is one test server standing in for all three providers'
// spent-status endpoints, under /whatsonchain, /bananablocks and /bitails.
// A provider with no answer set gets a 500.
type providerStub struct {
	srv     *httptest.Server
	mu      sync.Mutex
	answers map[string]stubAnswer
	delays  map[string]time.Duration
	calls   map[string]int
}

func newProviderStub(t *testing.T) *providerStub {
	t.Helper()
	s := &providerStub{answers: map[string]stubAnswer{}, delays: map[string]time.Duration{}, calls: map[string]int{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *providerStub) set(provider string, a stubAnswer) *providerStub {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[provider] = a
	return s
}

// delay holds provider's replies back for d, or until the request ends.
func (s *providerStub) delay(provider string, d time.Duration) *providerStub {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delays[provider] = d
	return s
}

func (s *providerStub) count(provider string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[provider]
}

// serve parses /whatsonchain/tx/{txid}/{vout}/spent,
// /bananablocks/txo/{txid}/{vout}/spend and
// /bitails/tx/{txid}/output/{vout}/status.
func (s *providerStub) serve(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 5 {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	provider, txid, voutText := parts[0], parts[2], parts[3]
	if provider == txsource.Bitails {
		voutText = parts[4]
	}
	vout, _ := strconv.ParseUint(voutText, 10, 32)
	s.mu.Lock()
	s.calls[provider]++
	answer, d := s.answers[provider], s.delays[provider]
	s.mu.Unlock()
	if d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-r.Context().Done():
			return
		}
	}
	if answer == nil {
		answer = answerStatus(http.StatusInternalServerError)
	}
	code, body := answer(provider, txid, uint32(vout))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

// providers is a *txsource.Providers over this stub in order: the same
// clients and gates, with each provider's real pacing, production uses.
func (s *providerStub) providers(t *testing.T, order ...string) *txsource.Providers {
	t.Helper()
	p, err := txsource.NewProviders(order, txsource.URLOverrides{
		WhatsOnChain: s.srv.URL + "/" + txsource.WhatsOnChain,
		BananaBlocks: s.srv.URL + "/" + txsource.BananaBlocks,
		Bitails:      s.srv.URL + "/" + txsource.Bitails,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeOutpoint is a well-formed outpoint no test transaction has.
func fakeOutpoint(i int) string {
	return chainhash.HashH([]byte(fmt.Sprintf("outpoint %d", i))).String() + "_0"
}

// spendPair is a source transaction whose output 0 is locked by lock, and
// a transaction spending that output with unlock. tag (the source's lock
// time) keeps pairs built from the same scripts distinct transactions.
func spendPair(tag uint32, lock, unlock script.Script) (source, spend *transaction.Transaction) {
	source = transaction.NewTransaction()
	source.LockTime = tag
	source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	spend = spendOf(source.TxID(), unlock)
	return source, spend
}

// spendOf is a transaction spending txid:0 with unlock.
func spendOf(txid *chainhash.Hash, unlock script.Script) *transaction.Transaction {
	spend := transaction.NewTransaction()
	spend.AddInput(&transaction.TransactionInput{
		SourceTXID: txid, SourceTxOutIndex: 0,
		UnlockingScript: &unlock, SequenceNumber: transaction.DefaultSequenceNumber,
	})
	spend.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
	return spend
}

// spendCase is one claim that spender spends outpoint, checked against src.
type spendCase struct {
	name     string
	outpoint string
	spender  string
	src      resolveTxSource
	genuine  bool
}

// spendMatrix is every case the spec requires a claimed spend to be checked
// against: a genuine, script-valid spend, and five claims that must never
// count as one — a different transaction served under the claimed
// spender's txid, or under the outpoint's own txid (ScriptVerifier's two
// hash checks), a spender none of whose inputs names the outpoint, a
// spender whose unlocking script fails the output's lock, and a spender
// that cannot be fetched at all.
func spendMatrix() []spendCase {
	lock, good, junk := script.Script{script.Op1, script.OpEQUAL}, script.Script{script.Op1}, script.Script{script.Op2}
	txs := func(list ...*transaction.Transaction) resolveTxSource {
		m := make(map[string]*transaction.Transaction, len(list))
		for _, tx := range list {
			m[tx.TxID().String()] = tx
		}
		return resolveTxSource{txs: m}
	}
	out := func(tx *transaction.Transaction) string { return tx.TxID().String() + "_0" }

	gSource, gSpend := spendPair(1, lock, good)

	// Served under a txid that is not its own: without the spender hash
	// check this would verify as a spend by forged.
	wSource, wSpend := spendPair(2, lock, good)
	forged := strings.Repeat("e", 64)
	wrongSpender := txs(wSource, wSpend)
	wrongSpender.txs[forged] = wSpend

	// The outpoint's txid serves another transaction with a lock the spend
	// satisfies: without the source hash check this would verify.
	claimed := chainhash.HashH([]byte("an outpoint whose transaction is served wrongly"))
	stand, _ := spendPair(3, lock, good)
	sSpend := spendOf(&claimed, good)
	wrongSource := txs(sSpend)
	wrongSource.txs[claimed.String()] = stand

	nSource, _ := spendPair(4, lock, good)
	otherSource, otherSpend := spendPair(5, lock, good)
	jSource, jSpend := spendPair(6, lock, junk)
	uSource, uSpend := spendPair(7, lock, good)

	return []spendCase{
		{name: "genuine", outpoint: out(gSource), spender: gSpend.TxID().String(), src: txs(gSource, gSpend), genuine: true},
		{name: "wrong spender hash", outpoint: out(wSource), spender: forged, src: wrongSpender},
		{name: "wrong source hash", outpoint: claimed.String() + "_0", spender: sSpend.TxID().String(), src: wrongSource},
		{name: "no matching input", outpoint: out(nSource), spender: otherSpend.TxID().String(), src: txs(nSource, otherSource, otherSpend)},
		{name: "junk unlocking script", outpoint: out(jSource), spender: jSpend.TxID().String(), src: txs(jSource, jSpend)},
		{name: "unfetchable spender", outpoint: out(uSource), spender: uSpend.TxID().String(), src: txs(uSource)},
	}
}

// waitFor polls cond every few milliseconds for up to two seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// switchSource serves inner's transactions, but while hanging is set each
// Tx blocks: until ctx ends (honourCtx) or, ignoring ctx entirely, until
// release is closed.
type switchSource struct {
	inner     resolveTxSource
	honourCtx bool
	hanging   atomic.Bool
	release   chan struct{}
}

func newSwitchSource(t *testing.T, inner resolveTxSource, honourCtx bool) *switchSource {
	s := &switchSource{inner: inner, honourCtx: honourCtx, release: make(chan struct{})}
	t.Cleanup(func() { close(s.release) })
	return s
}

func (s *switchSource) Tx(ctx context.Context, txid string) (*transaction.Transaction, error) {
	if s.hanging.Load() {
		if s.honourCtx {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-s.release:
			}
		} else {
			<-s.release
		}
	}
	return s.inner.Tx(ctx, txid)
}

func (s *switchSource) TransactionHeight(ctx context.Context, txid string, tx *transaction.Transaction) (uint32, error) {
	return s.inner.TransactionHeight(ctx, txid, tx)
}

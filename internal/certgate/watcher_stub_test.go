package certgate

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// claimStub is one test server standing in for every provider's
// spent-status endpoint, in each provider's real reply shape (echoing the
// outpoint asked about, as internal/txsource's strict parsers require):
// claimer names spender as spending any outpoint, and every other provider
// answers "unspent". With fail set, every provider answers HTTP 500.
type claimStub struct {
	srv *httptest.Server

	mu      sync.Mutex
	claimer string
	spender string
	fail    bool
	calls   int
}

func newClaimStub(t *testing.T, claimer, spender string) *claimStub {
	t.Helper()
	s := &claimStub{claimer: claimer, spender: spender}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *claimStub) set(claimer, spender string, fail bool) {
	s.mu.Lock()
	s.claimer, s.spender, s.fail = claimer, spender, fail
	s.mu.Unlock()
}

func (s *claimStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// serve answers /whatsonchain/tx/{txid}/{vout}/spent,
// /bananablocks/txo/{txid}/{vout}/spend and
// /bitails/tx/{txid}/output/{vout}/status.
func (s *claimStub) serve(w http.ResponseWriter, r *http.Request) {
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
	s.calls++
	claims, spender, fail := provider == s.claimer, s.spender, s.fail
	s.mu.Unlock()

	code, body := http.StatusOK, ""
	switch {
	case fail:
		code, body = http.StatusInternalServerError, `{"error":"stub"}`
	case provider == txsource.WhatsOnChain && claims:
		body = `{"txid":"` + spender + `","vin":0,"status":"confirmed"}`
	case provider == txsource.WhatsOnChain:
		code, body = http.StatusNotFound, `{"error":"not found"}`
	case provider == txsource.BananaBlocks && claims:
		body = fmt.Sprintf(`{"spent":true,"spentTxid":"%s","txid":"%s","vout":%d,"spendScope":"confirmed"}`, spender, txid, vout)
	case provider == txsource.BananaBlocks:
		body = fmt.Sprintf(`{"spent":false,"txid":"%s","vout":%d}`, txid, vout)
	default:
		body = fmt.Sprintf(`{"txid":"%s","index":%d,"status":"exists","spent":false}`, txid, vout)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

// providers is a *txsource.Providers over this stub in order, with each
// provider's real client and gate.
func (s *claimStub) providers(t *testing.T, order ...string) *txsource.Providers {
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

// revocationCase is one claim that spender spends a certificate's
// revocation outpoint, checked against src.
type revocationCase struct {
	name     string
	outpoint *transaction.Outpoint
	spender  string
	src      propertyTransactionSource
	genuine  bool
}

// revocationMatrix is a genuine, script-valid spend of a revocation
// outpoint and every hostile shape of claim that must never count as one:
// a different transaction served under the claimed spender's txid, or
// under the outpoint's own txid, a spender none of whose inputs names the
// outpoint, a spender whose unlocking script fails the output's lock, and
// a spender that cannot be fetched.
func revocationMatrix() []revocationCase {
	lock, good, junk := script.Script{script.Op1, script.OpEQUAL}, script.Script{script.Op1}, script.Script{script.Op2}
	spendOf := func(txid *chainhash.Hash, unlock script.Script) *transaction.Transaction {
		spend := transaction.NewTransaction()
		spend.AddInput(&transaction.TransactionInput{
			SourceTXID: txid, SourceTxOutIndex: 0, UnlockingScript: &unlock, SequenceNumber: transaction.DefaultSequenceNumber,
		})
		spend.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
		return spend
	}
	pair := func(tag uint32, unlock script.Script) (*transaction.Transaction, *transaction.Transaction) {
		source := transaction.NewTransaction()
		source.LockTime = tag // keeps pairs built from the same scripts distinct
		source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
		return source, spendOf(source.TxID(), unlock)
	}
	txs := func(list ...*transaction.Transaction) propertyTransactionSource {
		m := map[string]*transaction.Transaction{}
		for _, tx := range list {
			m[tx.TxID().String()] = tx
		}
		return propertyTransactionSource{txs: m}
	}
	out := func(tx *transaction.Transaction) *transaction.Outpoint {
		return &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	}

	gSource, gSpend := pair(1, good)
	wSource, wSpend := pair(2, good)
	forged := strings.Repeat("e", 64)
	wrongSpender := txs(wSource, wSpend)
	wrongSpender.txs[forged] = wSpend
	claimed := chainhash.HashH([]byte("a revocation outpoint whose transaction is served wrongly"))
	stand, _ := pair(3, good)
	sSpend := spendOf(&claimed, good)
	wrongSource := txs(sSpend)
	wrongSource.txs[claimed.String()] = stand
	nSource, _ := pair(4, good)
	otherSource, otherSpend := pair(5, good)
	jSource, jSpend := pair(6, junk)
	uSource, uSpend := pair(7, good)

	return []revocationCase{
		{name: "genuine", outpoint: out(gSource), spender: gSpend.TxID().String(), src: txs(gSource, gSpend), genuine: true},
		{name: "wrong spender hash", outpoint: out(wSource), spender: forged, src: wrongSpender},
		{name: "wrong source hash", outpoint: &transaction.Outpoint{Txid: claimed, Index: 0}, spender: sSpend.TxID().String(), src: wrongSource},
		{name: "no matching input", outpoint: out(nSource), spender: otherSpend.TxID().String(), src: txs(nSource, otherSource, otherSpend)},
		{name: "junk unlocking script", outpoint: out(jSource), spender: jSpend.TxID().String(), src: txs(jSource, jSpend)},
		{name: "unfetchable spender", outpoint: out(uSource), spender: uSpend.TxID().String(), src: txs(uSource)},
	}
}

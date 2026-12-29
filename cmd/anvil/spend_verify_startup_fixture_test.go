package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// outsideCalls stands in for http.DefaultTransport, which every provider,
// proof-fetch and spend-watch client uses: it forwards a loopback request
// (the test's stub) and refuses, recording, any other, so the test makes
// no outside network call and still sees every one it would have made.
type outsideCalls struct {
	next    http.RoundTripper
	mu      sync.Mutex
	refused []string
}

func guardOutsideCalls(t *testing.T) *outsideCalls {
	t.Helper()
	return guardOutsideCallsThrough(t, http.DefaultTransport)
}

func guardOutsideCallsThrough(t *testing.T, next http.RoundTripper) *outsideCalls {
	t.Helper()
	g := &outsideCalls{next: next}
	oldClient, oldTransport := http.DefaultClient, http.DefaultTransport
	http.DefaultTransport = g
	netguard.SetRoundTripperForTest(t, g)
	http.DefaultClient = &http.Client{Transport: g}
	t.Cleanup(func() { http.DefaultClient, http.DefaultTransport = oldClient, oldTransport })
	return g
}

func (g *outsideCalls) RoundTrip(r *http.Request) (*http.Response, error) {
	if ip := net.ParseIP(r.URL.Hostname()); ip != nil && ip.IsLoopback() {
		return g.next.RoundTrip(r)
	}
	g.mu.Lock()
	g.refused = append(g.refused, r.URL.String())
	g.mu.Unlock()
	return nil, errors.New("outside network call refused in test")
}

// spentLookups returns the refused calls that were spent-status lookups:
// what the spend watch's built-in WhatsOnChain client makes when it has no
// provider list.
func (g *outsideCalls) spentLookups() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, u := range g.refused {
		if strings.HasSuffix(u, "/spent") || strings.HasSuffix(u, "/spend") || strings.HasSuffix(u, "/status") {
			out = append(out, u)
		}
	}
	return out
}

// startupStub is one test server standing in for every provider, under
// /whatsonchain, /bananablocks and /bitails: their raw-transaction
// endpoints serve raw (by txid), and their spent-status endpoints answer
// in each provider's reply shape, echoing the outpoint asked about. A
// provider in claimers claims claims[txid] as the spender of an outpoint
// of txid (Bitails, unable to name one, answers its "unknown"); every
// other answer is "unspent".
type startupStub struct {
	srv      *httptest.Server
	claimers map[string]bool
	claims   map[string]string
	raw      map[string]string
	known    map[string]bool

	mu         sync.Mutex
	spentCalls int
}

func newStartupStub(t *testing.T, c startupCase) *startupStub {
	t.Helper()
	s := &startupStub{
		claimers: map[string]bool{txsource.WhatsOnChain: true},
		claims:   map[string]string{c.txid(): c.spender},
		raw:      c.raw,
		known:    map[string]bool{c.txid(): true, c.spender: true},
	}
	if c.genuine { // every honest provider sees a real spend
		s.claimers[txsource.BananaBlocks], s.claimers[txsource.Bitails] = true, true
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *startupStub) spent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spentCalls
}

func (s *startupStub) serve(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) == 3 && parts[0] == txsource.WhatsOnChain && parts[1] == "tx" {
		if !s.known[parts[2]] {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"blockheight":0}`))
		return
	}
	if len(parts) >= 4 && parts[len(parts)-1] == "hex" {
		raw, ok := s.raw[parts[len(parts)-2]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(raw))
		return
	}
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
	s.spentCalls++
	s.mu.Unlock()
	spender := ""
	if s.claimers[provider] {
		spender = s.claims[txid]
	}
	code, body := http.StatusOK, ""
	switch {
	case provider == txsource.WhatsOnChain && spender != "":
		body = `{"txid":"` + spender + `","vin":0,"status":"confirmed"}`
	case provider == txsource.WhatsOnChain:
		code, body = http.StatusNotFound, `{"error":"not found"}`
	case provider == txsource.BananaBlocks && spender != "":
		body = fmt.Sprintf(`{"spent":true,"spentTxid":"%s","txid":"%s","vout":%d,"spendScope":"confirmed"}`, spender, txid, vout)
	case provider == txsource.BananaBlocks:
		body = fmt.Sprintf(`{"spent":false,"txid":"%s","vout":%d}`, txid, vout)
	case spender != "":
		body = fmt.Sprintf(`{"txid":"%s","index":%d,"status":"unknown"}`, txid, vout)
	default:
		body = fmt.Sprintf(`{"txid":"%s","index":%d,"status":"exists","spent":false}`, txid, vout)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

// startupCase is a persisted member's revocation outpoint and a claim
// that spender spends it. The transaction folder holds folder (file name
// txid, raw bytes), as a source transaction would be kept there; the
// providers' raw endpoints serve raw. Only a genuine case is a real,
// script-valid spend.
type startupCase struct {
	name     string
	outpoint *transaction.Outpoint
	spender  string
	folder   map[string][]byte
	raw      map[string]string
	genuine  bool
}

func (c startupCase) txid() string { return c.outpoint.Txid.String() }

// startupCases is a genuine spend and every hostile shape of claim: a
// spender served under a txid that is not its own, an outpoint whose
// folder file holds another transaction, a spender of another output, a
// spender whose unlocking script fails, and one nothing serves.
func startupCases() []startupCase {
	lock, good, junk := script.Script{script.Op1, script.OpEQUAL}, script.Script{script.Op1}, script.Script{script.Op2}
	spendOf := func(txid *chainhash.Hash, unlock script.Script) *transaction.Transaction {
		spend := transaction.NewTransaction()
		spend.AddInput(&transaction.TransactionInput{SourceTXID: txid, SourceTxOutIndex: 0, UnlockingScript: &unlock, SequenceNumber: transaction.DefaultSequenceNumber})
		spend.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
		return spend
	}
	pair := func(tag uint32, unlock script.Script) (*transaction.Transaction, *transaction.Transaction) {
		source := transaction.NewTransaction()
		source.LockTime = tag
		source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
		return source, spendOf(source.TxID(), unlock)
	}
	out := func(tx *transaction.Transaction) *transaction.Outpoint {
		return &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	}
	file := func(tx *transaction.Transaction) map[string][]byte {
		return map[string][]byte{tx.TxID().String(): tx.Bytes()}
	}
	served := func(tx *transaction.Transaction) map[string]string {
		return map[string]string{tx.TxID().String(): tx.Hex()}
	}

	gSource, gSpend := pair(1, good)
	wSource, wSpend := pair(2, good)
	forged := strings.Repeat("e", 64)
	claimed := chainhash.HashH([]byte("a revocation outpoint whose folder file holds another transaction"))
	stand, _ := pair(3, good)
	sSpend := spendOf(&claimed, good)
	nSource, _ := pair(4, good)
	_, otherSpend := pair(5, good)
	jSource, jSpend := pair(6, junk)
	uSource, uSpend := pair(7, good)
	return []startupCase{
		{name: "genuine", outpoint: out(gSource), spender: gSpend.TxID().String(), folder: file(gSource), raw: served(gSpend), genuine: true},
		{name: "spender under a forged txid", outpoint: out(wSource), spender: forged, folder: file(wSource), raw: map[string]string{forged: wSpend.Hex()}},
		{name: "outpoint's file holds another transaction", outpoint: &transaction.Outpoint{Txid: claimed, Index: 0}, spender: sSpend.TxID().String(),
			folder: map[string][]byte{claimed.String(): stand.Bytes()}, raw: served(sSpend)},
		{name: "spender of another output", outpoint: out(nSource), spender: otherSpend.TxID().String(), folder: file(nSource), raw: served(otherSpend)},
		{name: "junk unlocking script", outpoint: out(jSource), spender: jSpend.TxID().String(), folder: file(jSource), raw: served(jSpend)},
		{name: "unfetchable spender", outpoint: out(uSource), spender: uSpend.TxID().String(), folder: file(uSource)},
	}
}

// hexSource is a content.TxSource (the content server's P2P fetch) serving
// each transaction it holds as hex.
type hexSource map[string]string

func (s hexSource) FetchRawTx(txid string) (string, error) {
	if raw, ok := s[txid]; ok {
		return raw, nil
	}
	return "", errors.New("not held")
}

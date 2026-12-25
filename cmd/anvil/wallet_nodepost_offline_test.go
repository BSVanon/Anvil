package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
)

const offlineTopic = "tm_fixture"

type offlineTestChain struct {
	mu    sync.Mutex
	tip   uint32
	roots map[uint32]chainhash.Hash
}

func (c *offlineTestChain) CurrentHeight(context.Context) (uint32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tip, nil
}

func (c *offlineTestChain) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	expected, ok := c.roots[height]
	return ok && height <= c.tip && expected == *root, nil
}

func (c *offlineTestChain) PinRootAtDepth(context.Context, *chainhash.Hash, uint32, uint32) func() {
	return nil
}

func (c *offlineTestChain) HeightForHash(*p2pchainhash.Hash) (uint32, error) {
	return 0, errors.New("unknown block")
}

type offlineTestWallet struct{ settled []string }

func (*offlineTestWallet) SnapshotChange(context.Context, nodepost.Candidate) ([]nodepost.Change, error) {
	return []nodepost.Change{{Index: 0, Prefix: "fixture", Suffix: "fixture"}}, nil
}

func (w *offlineTestWallet) MergeMined(_ context.Context, c nodepost.Candidate, _ []byte, _ nodepost.ProofPin) error {
	w.settled = append(w.settled, "merge:"+c.TxID)
	return nil
}

func (w *offlineTestWallet) RetireConflict(_ context.Context, c nodepost.Candidate, competitor string, _ nodepost.ProofPin) error {
	w.settled = append(w.settled, "retire:"+c.TxID+":"+competitor)
	return nil
}

// offlineFixture is a three-input original over one mined parent, and a
// transaction that spends only the original's third input.
type offlineFixture struct {
	dir      string
	cfg      *config.Config
	chain    *offlineTestChain
	parent   *transaction.Transaction
	original *transaction.Transaction
	spender  *transaction.Transaction
	funding  []string
	status   sync.Map // txids sent to the configured WhatsOnChain tx-info lookup
	hosts    sync.Map // every host a request was sent to
}

func newOfflineFixture(t *testing.T) *offlineFixture {
	t.Helper()
	f := &offlineFixture{dir: t.TempDir(), chain: &offlineTestChain{tip: 900010, roots: map[uint32]chainhash.Hash{}}}
	op := func() *script.Script { return script.NewFromBytes([]byte{script.OpTRUE}) }
	f.parent = transaction.NewTransaction()
	f.parent.Inputs = []*transaction.TransactionInput{{SourceTXID: &chainhash.Hash{7}, UnlockingScript: op()}}
	for range 3 {
		f.parent.Outputs = append(f.parent.Outputs, &transaction.TransactionOutput{Satoshis: 1000, LockingScript: op()})
	}
	f.parent.MerklePath = transaction.NewMerklePath(900000, [][]*transaction.PathElement{{{Hash: f.parent.TxID(), Txid: new(true)}}})
	f.chain.roots[900000] = *f.parent.TxID()
	f.original = transaction.NewTransaction()
	for i := range 3 {
		f.original.Inputs = append(f.original.Inputs, &transaction.TransactionInput{
			SourceTXID: f.parent.TxID(), SourceTxOutIndex: uint32(i), SourceTransaction: f.parent, UnlockingScript: op(),
		})
		f.funding = append(f.funding, (transaction.Outpoint{Txid: *f.parent.TxID(), Index: uint32(i)}).String())
	}
	f.original.Outputs = []*transaction.TransactionOutput{{Satoshis: 2900, LockingScript: op()}}
	f.spender = transaction.NewTransaction()
	f.spender.Inputs = []*transaction.TransactionInput{{SourceTXID: f.parent.TxID(), SourceTxOutIndex: 2, UnlockingScript: script.NewFromBytes(nil)}}
	f.spender.Outputs = []*transaction.TransactionOutput{{Satoshis: 900, LockingScript: op()}}

	cfg, err := config.Parse([]byte("[providers]\norder = [\"whatsonchain\", \"bananablocks\"]\n" +
		"whatsonchain_url = \"http://woc.invalid\"\nbananablocks_url = \"http://bb.invalid\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Node.DataDir, cfg.ARC.Enabled, cfg.Wallet.NodePostAlarmBlocks = f.dir, false, 2
	cfg.Spent.RequestGap = "1ms"
	cfg.ContentSources.WhatsOnChain.RatePerSec, cfg.ContentSources.WhatsOnChain.Burst = 1000, 100
	cfg.ContentSources.BananaBlocks.RatePerSec, cfg.ContentSources.BananaBlocks.Burst = 1000, 100
	f.cfg = cfg

	signed, err := f.original.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	p := nodepost.Open(f.dir, 2, nodepost.Dependencies{Headers: f.chain, Wallet: &offlineTestWallet{}})
	if id, err := p.Submit(t.Context(), offlineTopic, signed, "fixture-reference", f.funding); err != nil || id != f.original.TxID().String() {
		t.Fatalf("submit original: %s %v", id, err)
	}
	f.chain.tip += 2
	return f
}

// providers answers every configured provider request. spentReply is the
// first provider's spent-status answer for input three; statusReply is the
// configured WhatsOnChain tx-info answer for the spender. Any other host,
// the public WhatsOnChain default included, is recorded and refused.
func (f *offlineFixture) providers(t *testing.T, spentReply, statusReply func() (int, string)) {
	t.Helper()
	parent, spender := f.parent.TxID().String(), f.spender.TxID().String()
	netguard.SetRoundTripperForTest(t, spentWireRoundTripper(func(r *http.Request) (*http.Response, error) {
		f.hosts.Store(r.URL.Host, true)
		code, body := http.StatusNotFound, ""
		path := r.URL.Path
		switch r.URL.Host {
		case "woc.invalid":
			switch path {
			case "/tx/" + parent + "/2/spent":
				code, body = spentReply()
			case "/tx/" + spender + "/hex":
				code, body = http.StatusOK, f.spender.Hex()
			case "/tx/" + parent + "/hex":
				code, body = http.StatusOK, f.parent.Hex()
			case "/tx/" + spender:
				f.status.Store(spender, true)
				code, body = statusReply()
			case "/tx/" + parent:
				f.status.Store(parent, true)
				code, body = http.StatusOK, `{"txid":"`+parent+`","blockheight":0}`
			}
		case "bb.invalid":
			for vout := range 3 {
				if path == "/txo/"+parent+"/"+string(rune('0'+vout))+"/spend" {
					code, body = http.StatusOK, `{"spent":false,"txid":"`+parent+`","vout":`+string(rune('0'+vout))+`}`
				}
			}
		default:
			return nil, errors.New("unexpected host " + r.URL.Host)
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}))
}

func offlineReply(code int, body string) func() (int, string) {
	return func() (int, string) { return code, body }
}

func (f *offlineFixture) proofStore(t *testing.T, txs ...*transaction.Transaction) *spv.ProofStore {
	t.Helper()
	store, err := spv.NewProofStore(filepath.Join(f.dir, "proofs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, tx := range txs {
		beef, err := tx.BEEF()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.StoreBEEF(beef); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// Item 1: the final review's sequence, plus an unavailable provider and a
// verified confirmed spend. Each refuses with the fixed code and changes
// nothing; none reaches the wallet or settles.
func TestOfflineReplacementRefusesUnresolvedInput(t *testing.T) {
	for _, mode := range []string{"unverified-mined-spend", "provider-unavailable", "confirmed-spend", "control-unspent"} {
		t.Run(mode, func(t *testing.T) {
			f := newOfflineFixture(t)
			spent := offlineReply(http.StatusOK, `{"txid":"`+f.spender.TxID().String()+`","vin":0,"status":"confirmed"}`)
			switch mode {
			case "provider-unavailable":
				spent = offlineReply(http.StatusServiceUnavailable, "")
			case "control-unspent":
				spent = offlineReply(http.StatusNotFound, "")
			}
			f.providers(t, spent, offlineReply(http.StatusServiceUnavailable, ""))
			proven := []*transaction.Transaction{f.parent}
			if mode == "confirmed-spend" {
				mined := f.spender.ShallowClone()
				mined.MerklePath = transaction.NewMerklePath(900005, [][]*transaction.PathElement{{{Hash: mined.TxID(), Txid: new(true)}}})
				f.chain.roots[900005] = *mined.TxID()
				proven = append(proven, mined)
			}
			proofs := f.proofStore(t, proven...)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			// The daemon-style check discards an unverified spend and accepts
			// the one stale unspent answer; a proven spend verifies.
			spends, _, err := offlineSpendChecker(f.cfg, f.chain, proofs, logger)
			if err != nil {
				t.Fatal(err)
			}
			spentNow, _, err := spends.Check(t.Context(), f.funding[2])
			if err != nil || spentNow != (mode == "confirmed-spend") {
				t.Fatalf("fixture answer for input three: spent=%v err=%v", spentNow, err)
			}
			journal := filepath.Join(f.dir, publication.JournalFileName)
			before, err := os.ReadFile(journal)
			if err != nil {
				t.Fatal(err)
			}
			lock, err := nodepost.LockDataDir(f.dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			p, err := offlineAdvertPoster(f.cfg, f.chain, proofs, logger, offlineTopic)
			if err != nil {
				t.Fatal(err)
			}
			reached := false
			id, err := p.ReplaceOfflineChecked(t.Context(), lock, offlineTopic, func(context.Context, nodepost.Candidate, *nodepost.Candidate, bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
				reached = true
				return nil, errors.New("fixture stops before the wallet")
			}, func(context.Context, nodepost.Candidate) bool {
				t.Fatal("wallet claim check was reached")
				return false
			})
			after, readErr := os.ReadFile(journal)
			if id != "" || !errors.Is(err, nodepost.ErrReplacement) || readErr != nil || !bytes.Equal(before, after) || nodepost.RecoveryInterrupted(f.dir) {
				t.Fatalf("refusal changed state: id=%q err=%v read=%v", id, err, readErr)
			}
			if reached != (mode == "control-unspent") {
				t.Fatalf("wallet preparation reached=%v in mode %s", reached, mode)
			}
			status, pending, err := p.Status(offlineTopic)
			if err != nil || !pending || status.Replacement != "" || status.TxID != f.original.TxID().String() {
				t.Fatalf("original entry changed: %+v %t %v", status, pending, err)
			}
		})
	}
}

// Item 3: with no proof directory the checker still verifies a spend claim
// (through the configured status lookup), so a verified spend beats a stale
// unspent.
func TestOfflineSpendCheckerWithoutProofDirectory(t *testing.T) {
	f := newOfflineFixture(t)
	spender := f.spender.TxID().String()
	f.providers(t, offlineReply(http.StatusOK, `{"txid":"`+spender+`","vin":0,"status":"confirmed"}`),
		offlineReply(http.StatusOK, `{"txid":"`+spender+`","blockheight":0}`))
	if _, err := os.Lstat(filepath.Join(f.dir, "proofs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture has a proof directory: %v", err)
	}
	spends, _, err := offlineSpendChecker(f.cfg, f.chain, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	spent, id, err := spends.Check(t.Context(), f.funding[2])
	if err != nil || !spent || id != spender {
		t.Fatalf("spend claim was not verified without a proof directory: spent=%v id=%q err=%v", spent, id, err)
	}
	if _, sent := f.status.Load(spender); !sent {
		t.Fatal("the spender txid did not reach the configured status lookup")
	}
	if spends.CheckUnspentEverywhere(t.Context(), f.funding[2], "") {
		t.Fatal("strict check accepted a verified spend")
	}
}

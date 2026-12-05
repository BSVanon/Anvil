package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// brc105CountingNodeWallet is the node wallet's handle with its insertions
// counted; it keeps the handle's BEEF verification and pots lock.
type brc105CountingNodeWallet struct {
	wallet.Interface
	insertions atomic.Int32
}

func (w *brc105CountingNodeWallet) InternalizeAction(ctx context.Context, args wallet.InternalizeActionArgs, originator string) (*wallet.InternalizeActionResult, error) {
	w.insertions.Add(1)
	return w.Interface.InternalizeAction(ctx, args, originator)
}

func (w *brc105CountingNodeWallet) VerifyAtomicBEEF(ctx context.Context, atomic []byte) (bool, error) {
	return w.Interface.(brc105BEEFVerifier).VerifyAtomicBEEF(ctx, atomic)
}

func (w *brc105CountingNodeWallet) LockPots()   { w.Interface.(interface{ LockPots() }).LockPots() }
func (w *brc105CountingNodeWallet) UnlockPots() { w.Interface.(interface{ UnlockPots() }).UnlockPots() }

// brc105NodeWalletWithHeaders opens a real node wallet over an empty header
// store, so no payer's merkle proof checks out until a header is added.
func brc105NodeWalletWithHeaders(t *testing.T) (*anvilwallet.NodeWallet, *headers.Store) {
	t.Helper()
	hs, err := headers.NewTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close() })
	key, _ := ec.NewPrivateKey()
	nw, err := anvilwallet.New(key.Wif(), t.TempDir(), hs, nil, nil, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nw.Close)
	return nw, hs
}

// A payment whose merkle proof names a root this node's headers do not hold
// is refused at the gate: 400, no record, no wallet call, nothing claimed; the
// same payment is served once the node holds the block.
func TestBRC105FabricatedMerkleRootIsRefusedAtTheGate(t *testing.T) {
	nw, hs := brc105NodeWalletWithHeaders(t)
	node := &brc105CountingNodeWallet{Interface: nw.Wallet()}
	payer := newBRC121Payer()
	clientWallet := &brc105BuildingWallet{Interface: wallet.NewTestWalletForRandomKey(t), payer: payer, mode: brc105BuiltValid}
	identity, err := clientWallet.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, t.TempDir(), &runs)
	defer gate.close()
	defer server.Close()
	capture := &brc105CaptureTransport{base: http.DefaultTransport}
	client := authhttp.New(clientWallet, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())

	var payments []string
	for i := 0; i < 3; i++ {
		resp := brc105Fetch(t, client, server.URL+"/paid", nil)
		var body codedError
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusBadRequest || body.Code != "ERR_PAYMENT_FAILED" {
			t.Fatalf("payment %d with a fabricated root: status=%d body=%+v, want 400 ERR_PAYMENT_FAILED", i, resp.StatusCode, body)
		}
		payments = append(payments, capture.payment())
	}
	if node.insertions.Load() != 0 || runs.Load() != 0 || brc105PendingCount(t, gate) != 0 {
		t.Fatalf("after three refused payments wallet=%d handler=%d records=%d, want 0,0,0", node.insertions.Load(), runs.Load(), brc105PendingCount(t, gate))
	}
	tag, err := gate.brc105IdentityTag(t.Context(), identity.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	for i, payment := range payments {
		prefix, txid := brc105PaymentPrefixAndTxID(t, payment)
		if gate.brc105.prefixes.claimedBy(prefix, tag, txid) {
			t.Fatalf("payment %d: the prefix is still claimed by the refused transaction", i)
		}
		if err := gate.brc105.prefixes.check(prefix, tag); err != nil {
			t.Fatalf("payment %d: the prefix is not claimable again: %v", i, err)
		}
	}
	gate.RetryBRC105Payments() // a tick has nothing to retry
	if node.insertions.Load() != 0 || brc105PendingCount(t, gate) != 0 {
		t.Fatalf("after a tick wallet=%d records=%d, want 0,0", node.insertions.Load(), brc105PendingCount(t, gate))
	}

	// The node learns the block the payer's funding was mined in; the same
	// payment, presented again, verifies and is served.
	prev, _ := hs.HashAtHeight(0)
	root, _ := p2pchainhash.NewHashFromStr(payer.source.TxID().String())
	if err := hs.AddHeaders(1, []*wire.BlockHeader{wire.NewBlockHeader(1, prev, root, 0x1d00ffff, 1)}); err != nil {
		t.Fatal(err)
	}
	resp := brc105Fetch(t, client, server.URL+"/paid", map[string]string{HeaderBSVPayment: payments[2]})
	if resp.StatusCode != http.StatusOK || node.insertions.Load() != 1 || runs.Load() != 1 {
		t.Fatalf("same payment once the block is known: status=%d wallet=%d handler=%d, want 200,1,1", resp.StatusCode, node.insertions.Load(), runs.Load())
	}
	if earnings, ordinary := brc105EarningsCount(t, nw.Wallet()); earnings != 1 || ordinary != 0 || brc105PendingCount(t, gate) != 0 {
		t.Fatalf("earnings=%d default=%d records=%d, want 1,0,0", earnings, ordinary, brc105PendingCount(t, gate))
	}
}

// brc105ClaimedLeftover writes one sound record of txid and claims its prefix
// for identity tag, the state an uncertain insertion leaves behind.
func brc105ClaimedLeftover(t *testing.T, gateWallet wallet.Interface, dataDir, prefix, tag, txid string) string {
	t.Helper()
	payer, _ := ec.NewPrivateKey()
	sealed, err := anvilwallet.SealEarningsDerivation(t.Context(), gateWallet, anvilwallet.EarningsDerivation{
		Protocol: brc121Protocol, KeyID: prefix + " suffix", Counterparty: hex.EncodeToString(payer.PubKey().Compressed()),
	}, "paymentMiddleware")
	if err != nil {
		t.Fatal(err)
	}
	store, err := openBRC105RecoveryStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.reserve(); err != nil {
		t.Fatal(err)
	}
	name, err := store.save(brc105RecoveryRecord{TxID: txid, BEEF: brc105AtomicPayment(t, 10), Derivation: sealed})
	if err != nil {
		t.Fatal(err)
	}
	store.close()
	prefixes, err := openBRC105PrefixStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := prefixes.issue(prefix, tag); err != nil {
		t.Fatal(err)
	}
	if err := prefixes.claim(prefix, tag, txid); err != nil {
		t.Fatal(err)
	}
	if err := prefixes.close(); err != nil {
		t.Fatal(err)
	}
	return name
}

// A record the wallet refuses conclusively at a tick pass is deleted, its
// prefix claim released and the refusal counted; a record whose verdict is
// uncertain stays.
func TestBRC105TickDeletesAndCountsAConclusivelyRefusedRecord(t *testing.T) {
	serverKey, _, _ := newKeyWallet(t)
	base := wallet.NewTestWallet(t, serverKey)
	node := &brc105ScriptedWallet{Interface: base, settle: func(call int, _ wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		if call == 1 {
			return nil, errors.New("failed to internalize action: failed to process internalizeAction: failed to upsert known tx: database is locked")
		}
		return nil, errors.New("failed to internalize action: failed to process internalizeAction: provided beef is not valid: txs=2 bumps=1 valid=0 structure is complete, so a merkle proof did not check out")
	}}
	dataDir := t.TempDir()
	prefix, tag, txid := "cHJlZml4", "tag", strings.Repeat("ab", 32)
	brc105ClaimedLeftover(t, base, dataDir, prefix, tag, txid)
	var runs atomic.Int32
	gate, server := newBRC105Harness(t, node, dataDir, &runs) // startup: the uncertain verdict keeps the record
	defer gate.close()
	defer server.Close()
	if node.callCount() != 1 || brc105PendingCount(t, gate) != 1 || !gate.brc105.prefixes.claimedBy(prefix, tag, txid) {
		t.Fatalf("after startup wallet=%d records=%d claimed=%v, want 1, 1, true", node.callCount(), brc105PendingCount(t, gate), gate.brc105.prefixes.claimedBy(prefix, tag, txid))
	}
	status := gate.brc105Status()
	if status["unresolved"] != 1 || status["refused"] != 0 {
		t.Fatalf("status after startup = %v, want unresolved 1, refused 0", status)
	}

	gate.RetryBRC105Payments() // the tick: a conclusive refusal
	if node.callCount() != 2 || brc105PendingCount(t, gate) != 0 {
		t.Fatalf("after the tick wallet=%d records=%d, want 2 and the record deleted", node.callCount(), brc105PendingCount(t, gate))
	}
	if gate.brc105.prefixes.claimedBy(prefix, tag, txid) {
		t.Fatal("the refused record's prefix is still claimed")
	}
	if err := gate.brc105.prefixes.check(prefix, tag); err != nil {
		t.Fatalf("the refused record's prefix is not claimable again: %v", err)
	}
	status = gate.brc105Status()
	if status["unresolved"] != 0 || status["refused"] != 1 || status["records"] != 0 {
		t.Fatalf("status after the tick = %v, want unresolved 0, refused 1, records 0", status)
	}
	if warning := gate.brc105RecoveryWarning(); warning != "" {
		t.Fatalf("warning after the tick = %q, want none: nothing is waiting", warning)
	}
	gate.RetryBRC105Payments() // nothing left
	if node.callCount() != 2 || gate.brc105Status()["refused"] != 1 {
		t.Fatalf("after a second tick wallet=%d status=%v, want no call and refused still 1", node.callCount(), gate.brc105Status())
	}
}

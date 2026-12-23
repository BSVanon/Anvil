package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

type emptyMintSpendChecker struct{}

func (emptyMintSpendChecker) CheckDetailed(context.Context, string) (spendwatch.DetailedResult, error) {
	return spendwatch.DetailedResult{Status: spendwatch.StatusUnknown}, nil
}

// fundedNodeWallet is a real node wallet funded with one wallet payment of
// sats (BRC-29, from a random sender), spending overlaytest's mined funding
// output, internalized through the wallet's public interface.
func fundedNodeWallet(t *testing.T, sats uint64) *anvilwallet.NodeWallet {
	t.Helper()
	return fundedNodeWalletWithARC(t, sats, nil)
}

func fundedNodeWalletWithARC(t *testing.T, sats uint64, arc *txrelay.ARCClient) *anvilwallet.NodeWallet {
	return openFundedAdvertWallet(t, sats, arc, false).wallet
}

type fundedAdvertWallet struct {
	wallet  *anvilwallet.NodeWallet
	key     *ec.PrivateKey
	dir     string
	headers *headers.Store
	proofs  *spv.ProofStore
	coin    string
}

func openFundedAdvertWallet(t *testing.T, sats uint64, arc *txrelay.ARCClient, mined bool) fundedAdvertWallet {
	t.Helper()
	root := t.TempDir()
	hs, err := headers.NewTestStore(filepath.Join(root, "h"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hs.Close() })
	overlaytest.SeedFundingBlock(t, hs)
	ps, err := spv.NewProofStore(filepath.Join(root, "proofs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	walletDir := filepath.Join(root, "wallet")
	if err := os.MkdirAll(walletDir, 0o755); err != nil {
		t.Fatal(err)
	}
	broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(), arc, slog.Default())
	nw, err := anvilwallet.New(priv.Wif(), walletDir, hs, ps, broadcaster, arc, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nw.Close)

	f := fundedAdvertWallet{wallet: nw, key: priv, dir: walletDir, headers: hs, proofs: ps}
	f.coin = f.addFunding(t, sats, mined)
	return f
}

func (f fundedAdvertWallet) addFunding(t *testing.T, sats uint64, mined bool) string {
	t.Helper()
	ctx := t.Context()
	ps := f.proofs
	w := f.wallet.Wallet()
	identity, err := w.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	sender, _ := ec.NewPrivateKey()
	prefix, suffix := make([]byte, 8), make([]byte, 8)
	_, _ = rand.Read(prefix)
	_, _ = rand.Read(suffix)
	keyID := base64.StdEncoding.EncodeToString(prefix) + " " + base64.StdEncoding.EncodeToString(suffix)
	derived, err := sdk.NewKeyDeriver(sender).DerivePublicKey(sdk.Protocol{SecurityLevel: 2, Protocol: "3241645161d8"},
		keyID, sdk.Counterparty{Type: sdk.CounterpartyTypeOther, Counterparty: identity.PublicKey}, false)
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(derived, true)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}
	payment := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: sats, LockingScript: lock})
	if mined {
		f.mine(t, payment)
	}
	beef, err := transaction.NewBeefFromTransaction(payment)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(payment.TxID())
	if err != nil {
		t.Fatal(err)
	}
	if mined {
		if _, err := ps.StoreBEEF(atomic); err != nil {
			t.Fatal(err)
		}
	}
	result, err := w.InternalizeAction(ctx, sdk.InternalizeActionArgs{
		Tx: atomic,
		Outputs: []sdk.InternalizeOutput{{OutputIndex: 0, Protocol: sdk.InternalizeProtocolWalletPayment,
			PaymentRemittance: &sdk.Payment{DerivationPrefix: prefix, DerivationSuffix: suffix, SenderIdentityKey: sender.PubKey()}}},
		Description: "test funding",
	}, "")
	if err != nil || result == nil || !result.Accepted {
		t.Fatalf("fund the node wallet: %v %+v", err, result)
	}
	return (transaction.Outpoint{Txid: *payment.TxID(), Index: 0}).String()
}

func (f fundedAdvertWallet) mine(t *testing.T, tx *transaction.Transaction) {
	t.Helper()
	prev, err := f.headers.HashAtHeight(f.headers.Tip())
	if err != nil {
		t.Fatal(err)
	}
	root := p2pchainhash.Hash(*tx.TxID())
	if err := f.headers.AddHeaders(f.headers.Tip()+1, []*wire.BlockHeader{wire.NewBlockHeader(1, prev, &root, 0x1d00ffff, 0)}); err != nil {
		t.Fatal(err)
	}
	tx.MerklePath, err = transaction.NewMerklePathFromCoinbaseTxid(tx.TxID(), f.headers.Tip())
	if err != nil {
		t.Fatal(err)
	}
}

// TestMintGateOnARealWalletMintsOnceThenWaits is T-4.3's gate half (plan
// §7): the real mint gate, reading a real node wallet through
// walletMintSources, in front of the real federation advertiser on that
// wallet (limitedAdvertiser, as the advert loops wire it). With no repair
// active, the first cycle mints exactly once; the wallet holds that mint as
// a pending transaction, so the next cycle makes no wallet create.
//
// The wallet half, on the healed Gate A wallet (no repair active, the mint
// funded from the real coin alone, pending then completed), is
// internal/wallet's TestGateAColo2ShapedWalletHeals. The two can't be one
// test: Gate A's builder needs the wallet package's unexported internals
// (its storage provider, chain evidence, scanner import and reconciler), test
// helpers can't cross packages, and package main can't be imported.
func TestMintGateOnARealWalletMintsOnceThenWaits(t *testing.T) {
	ctx := context.Background()
	nw := fundedNodeWallet(t, 50_000)
	clock := time.Now()
	gate := newAdvertMintGateAt(t.TempDir(), mintTestInterval, walletMintSources(nw), nil, func() time.Time { return clock })
	limited := limitedAdvertiser{Advertiser: federation.NewAdvertiser(nw.Wallet(), "https://node.example", nil, nil, nil), mint: gate}
	data := []*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_gate_probe"}}
	cycle := func() error {
		gate.StartCycle()
		defer gate.EndCycle()
		_, err := limited.CreateAdvertisements(data)
		return err
	}
	transactions := func() int64 {
		summary, err := nw.Summary(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var n int64
		for _, count := range summary.Transactions {
			n += count
		}
		return n
	}

	if nw.ReconcileSnapshot().RepairActive() {
		t.Fatal("repair must not be active")
	}
	before := transactions()
	if err := cycle(); err != nil {
		t.Fatalf("first cycle: %v", err)
	}
	if got := transactions(); got != before+1 || len(gate.st.Mints) != 1 {
		t.Fatalf("first cycle: wallet transactions %d -> %d, mints recorded %d; want one mint", before, got, len(gate.st.Mints))
	}
	mint := gate.st.Mints[0].TxID
	if v, err := nw.TxVerdict(ctx, mint); err != nil || v != anvilwallet.TxVerdictPending {
		t.Fatalf("the wallet's verdict on the mint: %v, %v; want pending", v, err)
	}

	clock = clock.Add(time.Minute)
	if err := cycle(); !errors.Is(err, errMintGated) || gate.state != mintReasonPending {
		t.Fatalf("next cycle: %v (gate state %q), want the pending rule to hold", err, gate.state)
	}
	if got := transactions(); got != before+1 || len(gate.st.Mints) != 1 {
		t.Fatalf("next cycle re-minted: wallet transactions %d, mints %d", got, len(gate.st.Mints))
	}
}

func TestMintGateStartsOpenFromMatchingSettledWalletMarker(t *testing.T) {
	root := t.TempDir()
	hs, err := headers.NewTestStore(filepath.Join(root, "h"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hs.Close() })
	overlaytest.SeedFundingBlock(t, hs)
	ps, err := spv.NewProofStore(filepath.Join(root, "proofs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	walletDir := filepath.Join(root, "wallet")
	if err := os.MkdirAll(walletDir, 0o755); err != nil {
		t.Fatal(err)
	}
	open := func(withScanner bool) *anvilwallet.NodeWallet {
		var arc *txrelay.ARCClient
		if withScanner {
			arc = txrelay.NewARCClient("http://scanner.invalid", "")
		}
		broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(), arc, slog.Default())
		nw, err := anvilwallet.New(priv.Wif(), walletDir, hs, ps, broadcaster, arc, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		return nw
	}

	first := open(false)
	if err := first.StartReconcile(anvilwallet.ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, emptyMintSpendChecker{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for first.ReconcileSnapshot().RepairActive() {
		if time.Now().After(deadline) {
			t.Fatalf("first wallet did not settle: %+v", first.ReconcileSnapshot())
		}
		time.Sleep(10 * time.Millisecond)
	}
	first.Close()

	restarted := open(true) // scanner keeps the first live cycle behind its startup wait
	t.Cleanup(restarted.Close)
	if err := restarted.StartReconcile(anvilwallet.ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, emptyMintSpendChecker{}); err != nil {
		t.Fatal(err)
	}
	if snap := restarted.ReconcileSnapshot(); snap.RepairActive() || !snap.Settled {
		t.Fatalf("matching marker did not start settled: %+v", snap)
	}
	gate := newAdvertMintGate(t.TempDir(), mintTestInterval, walletMintSources(restarted), nil)
	if err := gate.Allow(); err != nil {
		t.Fatalf("settled restart kept the mint gate closed: %v", err)
	}
}

package wallet

import (
	"context"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// identityLockOf is the P2PKH locking script of the wallet's identity key:
// the script of the coins the scanner sweeps into default.
func identityLockOf(t *testing.T, nw *NodeWallet) *script.Script {
	t.Helper()
	identity, err := nw.inner.GetPublicKey(context.Background(), sdk.GetPublicKeyArgs{IdentityKey: true}, "anvil")
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(identity.PublicKey, true)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}
	return lock
}

// sweepsOf is the wallet's sweeps of coin (by the sweep description), txid
// to status.
func sweepsOf(t *testing.T, nw *NodeWallet, coin scannerPaymentFixture) map[string]wdk.TxStatus {
	t.Helper()
	rows, err := nw.provider.TransactionEntity().Read().Find(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := sweepDescription(coin.utxo.TxHash, coin.utxo.TxPos)
	found := map[string]wdk.TxStatus{}
	for _, row := range rows {
		if row.Description == want && row.TxID != nil {
			found[*row.TxID] = row.Status
		}
	}
	return found
}

// sweptIdentityCoin is a real wallet that has swept one identity coin of
// 50,000 sats through the real scanner, with the scanner's WoC stubbed to
// keep listing that coin as unspent. It returns the sweep's txid.
func sweptIdentityCoin(t *testing.T) (*NodeWallet, scannerPaymentFixture, string) {
	t.Helper()
	nw, _ := newStorageBroadcastWallet(t)
	coin := newScannerPaymentFixture(t, nw, identityLockOf(t, nw), 50_000)
	setScannerFixture(t, nw.scanner, coin)
	if r, err := nw.scanner.Scan(context.Background()); err != nil || r.Internalized != 1 {
		t.Fatalf("first scan = %+v, %v; want one sweep", r, err)
	}
	sweeps := sweepsOf(t, nw, coin)
	if len(sweeps) != 1 {
		t.Fatalf("sweeps after the first scan: %v", sweeps)
	}
	for txid := range sweeps {
		return nw, coin, txid
	}
	return nil, coin, ""
}

// completeByReconcile mines txid seven deep on the fake chain, has the spend
// checker say it spent spent (confirmed), and runs one real reconcile cycle,
// which must complete it. It returns the reconciler.
func completeByReconcile(t *testing.T, nw *NodeWallet, txid string, spent outpoint) *Reconciler {
	t.Helper()
	ev := newFakeEvidence()
	nw.services.setChainEvidence(ev)
	beef, height := mineAt(t, nw.services, readKnownTx(t, nw, txid))
	for i := 1; i < 8; i++ {
		addStatusHeader(t, nw.services, &chainhash.Hash{byte(i), 0xab})
	}
	ev.beef[txid] = beef
	ev.set(txid, arcMinedAt(height), wocNotFound())
	p := &phantomWallet{nw: nw, spends: newFakeSpends()}
	p.spends.spentBy(spent.key(), txid, true)
	r := p.reconciler(t)
	nw.SetStatusOverride(r.cache)
	r.cycle(context.Background())
	if got := p.status(t, txid); got != wdk.TxStatusCompleted {
		t.Fatalf("the mined %s is %s after the reconcile, want completed", txid, got)
	}
	return r
}

// T-5.3 (b): a coin a pending sweep spends is in the known set, so a scan
// that still sees it listed does not sweep it again.
func TestPendingSweepKeepsItsCoinKnown(t *testing.T) {
	nw, coin, sweep := sweptIdentityCoin(t)
	if got := sweepsOf(t, nw, coin)[sweep]; got == wdk.TxStatusCompleted || got == wdk.TxStatusFailed {
		t.Fatalf("the fresh sweep is %s, want a pending status", got)
	}
	r, err := nw.scanner.Scan(context.Background())
	if err != nil || r.Internalized != 0 || r.AlreadyKnown != 1 {
		t.Fatalf("scan while the sweep is pending = %+v, %v; want the coin already known", r, err)
	}
	if n := len(sweepsOf(t, nw, coin)); n != 1 {
		t.Fatalf("%d sweeps of one coin, want 1", n)
	}
}

// T-5.3 (a): once the reconciler completes the real sweep (mined, deep), a
// stale listing of the coin it spent must not be swept again.
func TestStaleListingOfACoinSpentByACompletedSweepIsNotSweptAgain(t *testing.T) {
	ctx := context.Background()
	nw, coin, sweep := sweptIdentityCoin(t)
	r := completeByReconcile(t, nw, sweep, outpoint{txid: coin.utxo.TxHash, vout: coin.utxo.TxPos})
	before, err := BasketSatoshis(ctx, nw.inner, "default", "anvil")
	if err != nil {
		t.Fatal(err)
	}

	// The provider is stale: it still lists the coin the completed sweep spent.
	res, err := nw.scanner.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Internalized == 0 && res.AlreadyKnown == 1 {
		return
	}
	after, _ := BasketSatoshis(ctx, nw.inner, "default", "anvil")
	t.Logf("default balance before the stale scan %d, after %d", before, after)
	r.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	r.cycle(ctx)
	healed, _ := BasketSatoshis(ctx, nw.inner, "default", "anvil")
	t.Logf("one reconcile cycle past MinAge later: sweeps %v, default balance %d", sweepsOf(t, nw, coin), healed)
	t.Fatalf("a stale listing of a coin its completed sweep spent was swept again: scan %+v", res)
}

// The same gap for a withdrawal: once the withdrawal of an earning is
// completed, a stale listing of the earning must not insert it again.
func TestStaleListingOfAnEarningSpentByACompletedWithdrawalIsNotInsertedAgain(t *testing.T) {
	ctx := context.Background()
	nw, _ := newStorageBroadcastWallet(t)
	record, lock := liveDerivedPaymentScript(t, nw, "withdrawn-then-listed")
	payment := newScannerPaymentFixture(t, nw, lock, 10_000)
	txid := payment.tx.TxID().String()
	if err := InternalizeEarnings(ctx, nw.inner, payment.beef, 0, EarningsDerivation{
		Protocol: record.Protocol, KeyID: record.KeyID, Counterparty: record.Counterparty,
	}, "Direct payment", nil, "anvil-scanner"); err != nil {
		t.Fatal(err)
	}
	withdrawn, err := nw.Withdraw(ctx, WithdrawRequest{Address: withdrawTestAddress(t)})
	if err != nil {
		t.Fatal(err)
	}
	r := completeByReconcile(t, nw, withdrawn.TxID, outpoint{txid: txid, vout: 0})

	setScannerFixtures(t, nw.scanner, payment)
	res, err := nw.scanner.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Internalized == 0 {
		return
	}
	r.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	r.cycle(ctx)
	held, _ := BasketSatoshis(ctx, nw.inner, EarningsBasket, "anvil")
	rows, _ := nw.provider.OutputsEntity().Read().TxID().Equals(txid).Find(ctx)
	for _, o := range rows {
		t.Logf("withdrawn earning %s:%d after a later cycle: spendable=%v spent_by=%v; earnings balance %d",
			txid, o.Vout, o.Spendable, o.SpentBy, held)
	}
	t.Fatalf("a stale listing of an earning its completed withdrawal spent was inserted again: scan %+v", res)
}

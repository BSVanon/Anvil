package wallet

import (
	"context"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// gateAPhantoms is K, Gate A's default scale: the never-mined re-sweeps of
// the one identity coin.
const gateAPhantoms = 50

// TestGateAColo2ShapedWalletHeals is Gate A (plan §7): a COLO-2-shaped
// wallet on the real toolbox, healed by the real reconciler on fake chain
// evidence, then checked against the expected outcome (plan §6):
//
//  1. the real sweep is completed, its proof stored, its change fundable in
//     the mined tier;
//  2. every phantom sweep is failed as a double spend of the coin the real
//     sweep spent, and its change is let go;
//  3. every advert of the change chain is failed as a dead descendant, its
//     change let go;
//  4. the sending adverts, which spend phantom change, fail the same way;
//  5. the default balance is exactly the real sweep's change, funding
//     selects only it, the reconciler is settled with no backlog, the
//     inputs of the failed txs stay claimed, and the summary counts match.
//
// Then T-5.3 (a stale listing of the coin is not swept again) and the
// wallet half of T-4.3 (the healed wallet reports no repair, mints from the
// real coin alone, and reports the mint pending, then completed); the gate
// half is cmd/anvil's TestMintGateOnARealWalletMintsOnceThenWaits.
func TestGateAColo2ShapedWalletHeals(t *testing.T) {
	start := time.Now()
	shape := gateAShape{phantoms: gateAPhantoms, adverts: 6, refused: 2, sending: 2}
	g := buildGateAWallet(t, shape)
	built := time.Since(start)
	g.requireDamagedShape(t)

	r := g.reconciler()
	if !g.nw.ReconcileSnapshot().RepairActive() {
		t.Fatal("repair must be active before the first settled pass")
	}
	healStart := time.Now()
	cycles := g.heal(t, r, 60)
	healed := time.Since(healStart)

	g.requireRealCompleted(t)
	g.requirePhantomSweepsDead(t)
	g.requireAdvertsDead(t)
	g.requireEndState(t, shape)
	g.requireNoResweep(t)
	g.requireMintFromTheRealCoin(t, r)
	t.Logf("Gate A K=%d: built in %s; healed in %d cycles, %s; totals %+v",
		shape.phantoms, built.Round(time.Millisecond), cycles, healed.Round(time.Millisecond), r.Snapshot().Totals)
}

// requireDamagedShape checks the fixture is the damaged shape before any
// repair: every sweep spends the one coin and is pending; the adverts form a
// change chain rooted in phantom change; the sending adverts spend phantom
// change; the default balance is inflated by the phantoms, and funding picks
// phantom change.
func (g *gateAWallet) requireDamagedShape(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for _, txid := range append(append([]string{}, g.phantoms...), g.real) {
		in := g.inputsOf(t, txid)
		if len(in) != 1 || in[0] != g.coinOut || storageTransactionStatus(t, g.nw, txid) != wdk.TxStatusUnproven {
			t.Fatalf("sweep %s: inputs %v, status %s", txid, in, storageTransactionStatus(t, g.nw, txid))
		}
	}
	for i, txid := range g.adverts {
		parents := g.phantoms
		if i > 0 {
			parents = g.adverts[i-1 : i]
		}
		ok := false
		for _, parent := range parents {
			ok = ok || g.spendsFrom(t, txid, parent)
		}
		if !ok {
			t.Fatalf("advert %d spends %v, not the change of %v", i, g.inputsOf(t, txid), parents)
		}
	}
	for _, txid := range g.sending {
		dead := false
		for _, in := range g.inputsOf(t, txid) {
			dead = dead || inSet(in.txid, g.phantoms) || inSet(in.txid, g.adverts)
		}
		if !dead {
			t.Fatalf("sending advert %s spends %v, no phantom change", txid, g.inputsOf(t, txid))
		}
	}
	balance, err := BasketSatoshis(ctx, g.nw.inner, wdk.BasketNameForChange, "anvil")
	if err != nil || balance <= g.realSats {
		t.Fatalf("default balance before repair %d (%v), want inflated above %d", balance, err, g.realSats)
	}
	inputs, ref, err := selectFunding(t, g.nw, 1000)
	if err != nil {
		t.Fatal(err)
	}
	abortFunding(t, g.nw, ref)
	for _, in := range inputs {
		if in.txid == g.real {
			t.Fatalf("funding before repair picked the real coin %v; the fixture must pin phantom funding", inputs)
		}
	}
}

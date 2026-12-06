package wallet

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	upgradeAppBasket = "app-tokens"
	upgradeAppLabel  = "app-action"
)

// preUpgradeImport sweeps an identity coin into default the way the scanner
// did before the earnings pots existed (the same CreateAction arguments,
// then signAction): the coin is spent into wallet change under the
// p2pkh-funding label.
func preUpgradeImport(t *testing.T, nw *NodeWallet, coin scannerPaymentFixture) {
	t.Helper()
	ctx := context.Background()
	outpoint := transaction.Outpoint{Txid: *coin.tx.TxID(), Index: coin.utxo.TxPos}
	trustSelf := sdk.TrustSelf("known")
	var car *sdk.CreateActionResult
	err := whenUnlocked(func() (err error) {
		car, err = nw.inner.CreateAction(ctx, sdk.CreateActionArgs{
			Description: fmt.Sprintf("Import P2PKH UTXO %s:%d", coin.utxo.TxHash[:16], coin.utxo.TxPos),
			InputBEEF:   coin.beef,
			Inputs: []sdk.CreateActionInput{{
				Outpoint: outpoint, InputDescription: "fund wallet from P2PKH", UnlockingScriptLength: 108,
			}},
			Labels:  []string{"p2pkh-funding"},
			Options: &sdk.CreateActionOptions{TrustSelf: trustSelf},
		}, "anvil-scanner")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if car.SignableTransaction != nil {
		if err := nw.scanner.signAndComplete(ctx, car, coin.tx, coin.utxo); err != nil {
			t.Fatal(err)
		}
	}
}

type walletSnapshot struct {
	Outputs map[string][]string
	Actions map[string][]string
}

func snapshotWallet(t *testing.T, nw *NodeWallet) walletSnapshot {
	t.Helper()
	ctx := context.Background()
	snapshot := walletSnapshot{Outputs: map[string][]string{}, Actions: map[string][]string{}}
	for _, basket := range []string{"default", upgradeAppBasket, EarningsBasket, BondBasket} {
		listed, err := ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: basket}, "upgrade-test")
		if err != nil {
			t.Fatal(err)
		}
		outputs := []string{}
		for _, output := range listed.Outputs {
			outputs = append(outputs, fmt.Sprintf("%s=%d", output.Outpoint.String(), output.Satoshis))
		}
		sort.Strings(outputs)
		snapshot.Outputs[basket] = outputs
	}
	limit := uint32(100)
	for _, label := range []string{"p2pkh-funding", upgradeAppLabel} {
		listed, err := nw.inner.ListActions(ctx, sdk.ListActionsArgs{Labels: []string{label}, Limit: &limit}, "upgrade-test")
		if err != nil {
			t.Fatal(err)
		}
		actions := []string{}
		for _, action := range listed.Actions {
			actions = append(actions, action.Txid.String())
		}
		sort.Strings(actions)
		snapshot.Actions[label] = actions
	}
	return snapshot
}

type preUpgradeWallet struct {
	upgraded      *NodeWallet
	identityLock  *script.Script
	swept         scannerPaymentFixture
	before        walletSnapshot
	defaultBefore uint64
}

// openPreUpgradeWallet writes a wallet database the way a node did before the
// earnings pots existed (default funded, an app output in its own basket, an
// identity coin swept into default), closes it and reopens it with the bond
// short.
func openPreUpgradeWallet(t *testing.T) preUpgradeWallet {
	t.Helper()
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	ctx := context.Background()
	identity, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "upgrade-test")
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(identity.PublicKey, true)
	if err != nil {
		t.Fatal(err)
	}
	identityLock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}

	fundStorageWallet(t, nw)
	appLock, _ := script.NewFromHex("76a9140000000000000000000000000000000000000000ac")
	if err := whenUnlocked(func() error {
		_, err := nw.inner.CreateAction(ctx, sdk.CreateActionArgs{
			Description: "app output kept in its own basket",
			Outputs: []sdk.CreateActionOutput{{
				LockingScript: []byte(*appLock), Satoshis: 1000, Basket: upgradeAppBasket, OutputDescription: "app output",
			}},
			Labels: []string{upgradeAppLabel},
		}, "upgrade-test")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	swept := newScannerPaymentFixture(t, nw, identityLock, 5000)
	preUpgradeImport(t, nw, swept)
	before := snapshotWallet(t, nw)
	if len(before.Outputs["default"]) == 0 || len(before.Outputs[upgradeAppBasket]) != 1 ||
		len(before.Actions["p2pkh-funding"]) != 1 || len(before.Actions[upgradeAppLabel]) != 1 {
		t.Fatalf("pre-upgrade fixture incomplete: %+v", before)
	}
	defaultBefore, err := BasketSatoshis(ctx, nw.inner, "default", "upgrade-test")
	if err != nil {
		t.Fatal(err)
	}
	nw.Close()

	upgraded := reopen()
	upgraded.SetBondSats(10_000) // the bond is short
	return preUpgradeWallet{upgraded: upgraded, identityLock: identityLock, swept: swept, before: before, defaultBefore: defaultBefore}
}

func (w preUpgradeWallet) checkDefaultUnchanged(t *testing.T) {
	t.Helper()
	defaultAfter, err := BasketSatoshis(context.Background(), w.upgraded.inner, "default", "upgrade-test")
	if err != nil || defaultAfter != w.defaultBefore {
		t.Fatalf("default holds %d sats after the upgrade (error %v), want %d", defaultAfter, err, w.defaultBefore)
	}
}

// A wallet database written before the earnings pots keeps, after the
// upgrade, its baskets, its actions and its default funds, including the
// change from an identity coin the old scanner swept. With the bond short, the
// first scan after the upgrade puts only a newly received identity coin in
// bond and moves nothing already in the wallet; and a scan that still lists
// the swept identity coin (its sweep not yet seen as spending it) moves
// nothing into bond or earnings.
func TestPreUpgradeWalletKeepsBasketsActionsAndDefaultFunds(t *testing.T) {
	ctx := context.Background()
	t.Run("a new identity coin goes to bond", func(t *testing.T) {
		w := openPreUpgradeWallet(t)
		upgraded, before := w.upgraded, w.before
		// The swept coin is spent, so the address now lists only a new coin.
		fresh := newScannerPaymentFixture(t, upgraded, w.identityLock, 3000)
		setScannerFixture(t, upgraded.scanner, fresh)
		result, err := upgraded.scanner.Scan(ctx)
		if err != nil || result.Internalized != 1 || result.Errors != 0 {
			t.Fatalf("scan result=%+v error=%v", result, err)
		}
		after := snapshotWallet(t, upgraded)
		wantBond := []string{fmt.Sprintf("%s.%d=3000", fresh.utxo.TxHash, fresh.utxo.TxPos)}
		if !reflect.DeepEqual(after.Outputs[BondBasket], wantBond) || len(after.Outputs[EarningsBasket]) != 0 {
			t.Fatalf("pots after the first scan: bond %v earnings %v, want bond %v and no earnings",
				after.Outputs[BondBasket], after.Outputs[EarningsBasket], wantBond)
		}
		before.Outputs[BondBasket] = wantBond
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("the upgrade changed the wallet:\nbefore %+v\nafter  %+v", before, after)
		}
		w.checkDefaultUnchanged(t)
	})
	t.Run("a swept identity coin still listed moves nothing", func(t *testing.T) {
		w := openPreUpgradeWallet(t)
		upgraded, before := w.upgraded, w.before
		setScannerFixture(t, upgraded.scanner, w.swept)
		result, err := upgraded.scanner.Scan(ctx)
		if err != nil {
			t.Fatal(err)
		}
		after := snapshotWallet(t, upgraded)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("the upgrade changed the wallet (scan %+v):\nbefore %+v\nafter  %+v", result, before, after)
		}
		if len(after.Outputs[BondBasket]) != 0 || len(after.Outputs[EarningsBasket]) != 0 {
			t.Fatalf("pre-upgrade funds moved into a pot: %+v", after.Outputs)
		}
		if result.Internalized != 0 || result.AlreadyKnown != 1 || result.Errors != 0 {
			t.Fatalf("scan of the swept coin = %+v, want it already known", result)
		}
		w.checkDefaultUnchanged(t)
	})
}

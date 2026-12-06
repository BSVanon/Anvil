package wallet

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// The real sweep and the real withdrawal carry the node label, so a stop
// between their CreateAction and SignAction is recovered at the next start.
func TestSweepAndWithdrawalCarryTheNodeLabel(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	defer nw.Close()
	ctx := context.Background()
	identity, err := nw.inner.GetPublicKey(ctx, sdk.GetPublicKeyArgs{IdentityKey: true}, "label-scanner")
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
	coin := newScannerPaymentFixture(t, nw, lock, 1500)
	setScannerFixture(t, nw.scanner, coin)
	if result, err := nw.scanner.Scan(ctx); err != nil || result.Internalized != 1 {
		t.Fatalf("sweep scan result=%+v error=%v", result, err)
	}
	labelled := func() int {
		rows, err := nw.provider.TransactionEntity().Read().Labels().ContainAny(nodeaction.Label).Find(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if got := labelled(); got != 1 {
		t.Fatalf("node-labelled actions after the sweep = %d, want 1", got)
	}
	insertedEarning(t, nw, "label-withdraw")
	if _, err := nw.Withdraw(ctx, WithdrawRequest{Address: withdrawTestAddress(t)}); err != nil {
		t.Fatal(err)
	}
	if got := labelled(); got != 2 {
		t.Fatalf("node-labelled actions after the withdrawal = %d, want 2", got)
	}
}

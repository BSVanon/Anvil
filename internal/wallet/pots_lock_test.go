package wallet

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// countingInternalizer counts the insertions the scanner hands the wallet.
type countingInternalizer struct {
	earningsInternalizer
	count *atomic.Int32
}

func (c countingInternalizer) InternalizeAction(ctx context.Context, args sdk.InternalizeActionArgs, originator string) (*sdk.InternalizeActionResult, error) {
	c.count.Add(1)
	return c.earningsInternalizer.InternalizeAction(ctx, args, originator)
}

// gateStandIn is the API's wallet handle (which carries the pots lock) with an
// insertion that pauses mid-flight until released, or for a second.
type gateStandIn struct {
	sdk.Interface
	locker  potLocker
	started chan struct{}
	release chan struct{}
	count   *atomic.Int32
}

func (g *gateStandIn) LockPots()   { g.locker.LockPots() }
func (g *gateStandIn) UnlockPots() { g.locker.UnlockPots() }

func (g *gateStandIn) InternalizeAction(ctx context.Context, args sdk.InternalizeActionArgs, originator string) (*sdk.InternalizeActionResult, error) {
	close(g.started)
	select {
	case <-g.release:
	case <-time.After(time.Second):
	}
	g.count.Add(1)
	return g.Interface.InternalizeAction(ctx, args, originator)
}

// A gate insertion in flight when the scanner reaches its known set cannot
// land between that known set and the scanner's insertion: the scanner waits
// for it, then finds the payment known. The payment reaches the wallet once.
func TestPaymentInsertedDuringScanIsInsertedOnce(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	ctx := context.Background()
	record, lock := liveDerivedPaymentScript(t, nw, "inserted-during-scan")
	payment := newScannerPaymentFixture(t, nw, lock, 5000)
	setScannerFixtures(t, nw.scanner, payment)

	var scannerInserts, gateInserts atomic.Int32
	nw.scanner.insertInto = countingInternalizer{earningsInternalizer: nw.inner, count: &scannerInserts}
	handle := nw.Wallet()
	gate := &gateStandIn{
		Interface: handle, locker: handle.(potLocker),
		started: make(chan struct{}), release: make(chan struct{}), count: &gateInserts,
	}
	gateDone := make(chan error, 1)
	go func() {
		gateDone <- InternalizeEarnings(ctx, gate, payment.beef, 0, EarningsDerivation{
			Protocol: record.Protocol, KeyID: record.KeyID, Counterparty: record.Counterparty,
		}, "Direct payment", nil, "anvil-scanner")
	}()
	<-gate.started // the gate holds the pots lock, mid-insertion

	var gateDoneBeforeKnownSet bool
	nw.scanner.afterKnownSet = func() {
		// Between the known set and the insertion. With the lock the scanner
		// only gets here once the gate insertion has finished; without it the
		// gate is still mid-insertion and this release lets it land here.
		select {
		case err := <-gateDone:
			gateDoneBeforeKnownSet = true
			gateDone <- err
		default:
		}
		close(gate.release)
	}
	result, err := nw.scanner.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-gateDone; err != nil {
		t.Fatalf("gate insertion: %v", err)
	}
	if !gateDoneBeforeKnownSet {
		t.Fatal("the scanner read its known set while a gate insertion was in flight")
	}
	if total := scannerInserts.Load() + gateInserts.Load(); total != 1 || gateInserts.Load() != 1 {
		t.Fatalf("the payment reached the wallet %d times (scanner %d, gate %d), want once through the gate",
			total, scannerInserts.Load(), gateInserts.Load())
	}
	if result.Internalized != 0 || result.AlreadyKnown != 1 || result.Errors != 0 {
		t.Fatalf("scan during a gate insertion = %+v, want the payment already known", result)
	}
	earnings, err := ListAllOutputs(ctx, nw.inner, sdk.ListOutputsArgs{Basket: EarningsBasket}, "anvil-scanner")
	if err != nil || len(earnings.Outputs) != 1 || earnings.Outputs[0].Satoshis != 5000 {
		t.Fatalf("earnings = %+v error=%v, want the one 5000-sat payment", earnings, err)
	}
}

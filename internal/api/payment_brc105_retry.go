package api

import (
	"context"
	"fmt"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// A BRC-105 payment record that a stop, or an insertion the wallet did not
// complete, left behind is retried in passes: once at startup
// (resumeBRC105Payments) and once per auto-scan tick (RetryBRC105Payments,
// registered on the node wallet's scan loop by the daemon). A pass is one
// bounded walk over the records no running request owns, under one deadline;
// a record is deleted only once the wallet holds its transaction, so an
// unreadable record stays, counted, for the operator (brc105Status,
// brc105RecoveryWarning).

// RetryBRC105Payments runs one retry pass, unless one is running already.
func (pg *PaymentGate) RetryBRC105Payments() {
	if pg == nil || pg.brc105 == nil || pg.brc105.recovery == nil {
		return
	}
	if !pg.brc105.recovery.passMu.TryLock() {
		return
	}
	defer pg.brc105.recovery.passMu.Unlock()
	pg.resumeBRC105Payments()
}

// resumeBRC105Payments inserts every payment a stop left between its prefix
// claim and its insertion, under one deadline. A record is deleted only once
// the wallet holds its transaction; any other outcome keeps it for the next
// pass. The caller holds passMu, or runs before any tick can (startup).
func (pg *PaymentGate) resumeBRC105Payments() {
	store := pg.brc105.recovery
	names, err := store.pending()
	if err != nil {
		pg.logger.Error("BRC-105 payments kept from before a stop could not be listed")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), brc121RecordTimeout)
	defer cancel()
	kept := 0
	for _, name := range store.retryable() {
		if err := pg.resumeBRC105Payment(ctx, name); err != nil {
			kept++
		}
	}
	store.mu.Lock()
	store.unresolved = kept
	store.mu.Unlock()
	if kept > 0 {
		pg.logger.Error("BRC-105 payment records were not inserted; they stay for the next pass", "count", kept, "records", len(names))
	}
}

func (pg *PaymentGate) resumeBRC105Payment(ctx context.Context, name string) error {
	rec, err := pg.brc105.recovery.read(name)
	if err != nil {
		return err
	}
	if pg.brc105WalletHolds(ctx, rec.TxID) {
		pg.brc105.recovery.remove(name)
		return nil
	}
	if err := anvilwallet.InternalizeSealedEarnings(ctx, pg.brc105.wallet, rec.BEEF, rec.OutputIndex, rec.Derivation,
		"Payment for request", nil, "paymentMiddleware"); err != nil {
		return err
	}
	pg.brc105.recovery.remove(name)
	return nil
}

// brc105Status is the operator's view of the recovery store: records
// pending, the cap, and how many the last pass left in place.
func (pg *PaymentGate) brc105Status() map[string]interface{} {
	if pg == nil || pg.brc105 == nil || pg.brc105.recovery == nil {
		return nil
	}
	store := pg.brc105.recovery
	store.mu.Lock()
	defer store.mu.Unlock()
	return map[string]interface{}{"records": store.count, "cap": brc105RecoveryCapacity, "unresolved": store.unresolved}
}

// brc105RecoveryWarning is the operator health check: empty while every
// record was inserted, otherwise the count left (never a path or a record).
func (pg *PaymentGate) brc105RecoveryWarning() string {
	status := pg.brc105Status()
	if status == nil {
		return ""
	}
	unresolved, _ := status["unresolved"].(int)
	if unresolved == 0 {
		return ""
	}
	return fmt.Sprintf("%d BRC-105 payment records are waiting to be inserted into earnings; each scan tick retries them, and one that stays may be unreadable", unresolved)
}

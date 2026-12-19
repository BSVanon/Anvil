package api

import (
	"context"
	"errors"
	"fmt"
	"os"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// A BRC-105 payment record that a stop, or an insertion the wallet did not
// complete, left behind is retried in passes: once at startup
// (resumeBRC105Payments) and once per auto-scan tick (RetryBRC105Payments,
// registered on the node wallet's scan loop by the daemon). A pass is one
// bounded walk over the records no running request owns, under one deadline;
// an inserted record remains for the client's one attempt until its expiry.
// A record is deleted when the wallet refuses it conclusively (a verdict that cannot
// change for the same bytes), which also releases the payment's prefix claim
// and is counted as refused. An uncertain verdict and an unreadable record
// keep the record, counted, for the operator (brc105Status,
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
// claim and its insertion, under one deadline, and prunes expired inserted
// records. The caller holds passMu, or runs before any tick can (startup).
func (pg *PaymentGate) resumeBRC105Payments() {
	store := pg.brc105.recovery
	names, err := store.pending()
	if err != nil {
		pg.logger.Error("BRC-105 payments kept from before a stop could not be listed")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), brc121RecordTimeout)
	defer cancel()
	kept, refused := 0, 0
	for _, name := range store.retryable() {
		err := pg.resumeBRC105Payment(ctx, name)
		switch {
		case err == nil:
		case errors.Is(err, errBRC105RecoveryRefused):
			refused++
		default:
			kept++
		}
	}
	store.mu.Lock()
	store.unresolved = kept
	store.refused += refused
	store.mu.Unlock()
	if kept > 0 {
		pg.logger.Error("BRC-105 payment records were not inserted; they stay for the next pass", "count", kept, "records", len(names))
	}
}

var errBRC105RecoveryRefused = errors.New("BRC-105 recovery payment refused")

func (pg *PaymentGate) resumeBRC105Payment(ctx context.Context, name string) error {
	store := pg.brc105.recovery
	rec, taken, err := store.take(name)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !taken) {
		return nil
	}
	if err != nil {
		return err
	}
	defer store.release(name)
	if !rec.Inserted {
		if !pg.brc105WalletHolds(ctx, rec.TxID) {
			err := anvilwallet.InternalizeSealedEarnings(ctx, pg.brc105.wallet, rec.BEEF, rec.OutputIndex, rec.Derivation,
				"Payment for request", nil, "paymentMiddleware")
			if err != nil {
				if brc105PaymentRefused(err) {
					pg.forgetRefusedBRC105Record(name, rec.TxID)
					return errBRC105RecoveryRefused
				}
				return err
			}
		}
		if err := store.markInserted(name, rec); err != nil {
			return err
		}
		return nil
	}
	if rec.expired(store.now()) {
		return store.consume(name)
	}
	return nil
}

// forgetRefusedBRC105Record deletes a record the wallet refused for good and
// releases the prefix its payment claimed, so the payer may pay again.
func (pg *PaymentGate) forgetRefusedBRC105Record(name, txid string) {
	pg.brc105.recovery.remove(name)
	if prefix, held := pg.brc105.prefixes.prefixOf(txid); held {
		if err := pg.brc105.prefixes.release(prefix, txid); err != nil {
			pg.logger.Error("BRC-105 payment claim release failed after a refusal at a retry pass")
		}
	}
}

// prefixOf finds the prefix txid holds a claim on, if any.
func (s *brc105PrefixStore) prefixOf(txid string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for prefix, entry := range s.entries {
		if entry.used && txid != "" && entry.txid == txid {
			return prefix, true
		}
	}
	return "", false
}

// brc105Status is the operator's view of the recovery store: records
// pending, the cap, how many the last pass left in place, and how many the
// passes deleted on a conclusive refusal.
func (pg *PaymentGate) brc105Status() map[string]interface{} {
	if pg == nil || pg.brc105 == nil || pg.brc105.recovery == nil {
		return nil
	}
	store := pg.brc105.recovery
	store.mu.Lock()
	defer store.mu.Unlock()
	return map[string]interface{}{"records": store.count, "cap": brc105RecoveryCapacity, "unresolved": store.unresolved, "refused": store.refused}
}

// brc105RecoveryWarning is the operator health check: empty while nothing is
// waiting, otherwise the count left (never a path or a record), with the
// refused count beside it when a pass deleted refused records. A refused
// record alone is no warning: it was handled, and its payer may pay again.
func (pg *PaymentGate) brc105RecoveryWarning() string {
	status := pg.brc105Status()
	if status == nil {
		return ""
	}
	unresolved, _ := status["unresolved"].(int)
	if unresolved == 0 {
		return ""
	}
	warning := fmt.Sprintf("%d BRC-105 payment records are waiting to be inserted into earnings; each scan tick retries them, and one that stays may be unreadable", unresolved)
	if refused, _ := status["refused"].(int); refused > 0 {
		warning += fmt.Sprintf("; %d records were refused by the wallet for good and deleted", refused)
	}
	return warning
}

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/netguard"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// brc105Insertion is the outcome of inserting a verified BRC-105 payment.
type brc105Insertion int

const (
	brc105Inserted  brc105Insertion = iota // the wallet holds the payment
	brc105Refused                          // the wallet refused the payment itself; no retry can succeed
	brc105Uncertain                        // no answer, or a failure that passes: the same transaction retries
)

// brc105ConclusiveTexts are the toolbox wallet's verdicts that cannot change
// for the same bytes (go-wallet-toolbox v0.192.2; it has no error types for
// them, so the stable part of each text is the handle). Storage failures
// ("database is locked", a deadline, transport) are wrapped differently and
// stay uncertain.
var brc105ConclusiveTexts = []string{
	// pkg/wallet/wallet.go:676, the wallet's own validation of the arguments.
	"invalid internalize action args:",
	// pkg/storage/internal/actions/internalize_verify.go:61, the SPV verdict:
	// "provided beef is not valid: %s".
	"provided beef is not valid",
	// internalize_verify.go:39: "failed to create atomic beef from bytes: %w".
	"failed to create atomic beef from bytes",
	// pkg/storage/internal/actions/internalize.go:425: "output index %d is out
	// of range of provided tx outputs count %d".
	"out of range of provided tx outputs count",
}

// brc105PaymentRefused reports a wallet error that refuses the payment itself
// (the BEEF, its proofs or the paid output are invalid), after which no retry
// can succeed. Deadlines, cancellations, storage and transport errors are not
// refusals.
func brc105PaymentRefused(err error) bool {
	if errors.Is(err, anvilwallet.ErrBasketOutputRefused) {
		return true
	}
	text := err.Error()
	for _, conclusive := range brc105ConclusiveTexts {
		if strings.Contains(text, conclusive) {
			return true
		}
	}
	return false
}

// brc105WalletHolds reports whether the node wallet already holds txid, the
// read that makes a retried insertion idempotent.
func (pg *PaymentGate) brc105WalletHolds(ctx context.Context, txid string) bool {
	holder, ok := pg.brc105.wallet.(brc105TxHolder)
	if !ok {
		return false
	}
	res, err := holder.ListTransactions(ctx, wdk.ListTransactionsArgs{TxIDs: []string{txid}, Limit: 1}, brc121Originator)
	return err == nil && res != nil && (res.TotalTransactions > 0 || len(res.Transactions) > 0)
}

// insertBRC105Payment puts the verified payment into earnings. It runs on
// its own deadline, not the request's: a client that goes away does not stop
// the insertion of its payment (as on the direct path, payment_verify.go).
// On a retry, a transaction the wallet already holds counts as inserted.
func (pg *PaymentGate) insertBRC105Payment(parent context.Context, txid string, beef []byte, sealed string, retry bool) brc105Insertion {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), brc121RecordTimeout)
	defer cancel()
	if retry && pg.brc105WalletHolds(ctx, txid) {
		return brc105Inserted
	}
	err := anvilwallet.InternalizeSealedEarnings(ctx, pg.brc105.wallet, beef, 0, sealed, "Payment for request", nil, "paymentMiddleware")
	switch {
	case err == nil:
		return brc105Inserted
	case brc105PaymentRefused(err):
		return brc105Refused
	default:
		pg.logger.Error("BRC-105 payment insertion did not complete; its record is kept for a retry or the next start", "error_class", netguard.ErrorClass(err))
		return brc105Uncertain
	}
}

// writeBRC105InsertionUncertain answers a payment whose insertion did not
// complete: the same transaction, retried, is inserted or found held.
func writeBRC105InsertionUncertain(w http.ResponseWriter) {
	writeCodedUnavailable(w, directPaymentBusyRetry, "ERR_PAYMENT_OUTCOME_UNCERTAIN",
		"The node wallet has not recorded the BRC-105 payment yet; retry the same transaction rather than paying again.")
}

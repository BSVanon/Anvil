package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// The wallet's record of a payment: a fixed description and label, with
// nothing from the request, so the wallet holds no log of who asked for
// what. The reference middleware puts the request path in its description
// (402-pay server.ts:168); BRC-121 does not ask for it.
const (
	brc121Description = "BRC-121 payment"
	brc121Label       = "brc121 payment"
)

// brc121RecordTimeout bounds recording a payment the network has accepted. It
// runs on a context the client's disconnect does not end, so a payment ARC
// accepted is recorded whether or not its payer is still waiting.
const brc121RecordTimeout = 30 * time.Second

// acceptBRC121 takes the BRC-121 payment in h for a node price of price, in
// order: the headers (readBRC121Headers), the BEEF (readBRC121BEEF), the
// derivation (checkDerivation), the input scripts (verifyDirectPaymentInputs)
// and the BEEF's proofs against this node's headers (spv ValidateBEEF), the
// replay claim, the wallet's own record of the transaction, ARC, and the
// wallet recording it. Nothing is sent to ARC or stored before the payment
// is shown to pay this node's own derivation. A payment that passes the
// checks but is not recorded is kept in the journal (brc121_journal.go)
// unless ARC refused it outright: its payer has already broadcast it.
func (pg *PaymentGate) acceptBRC121(ctx context.Context, h http.Header, price int, client [32]byte, binding string) (*X402Receipt, error) {
	b := pg.brc121
	p, beef, err := readBRC121Headers(h, b.now())
	if err != nil {
		return nil, err
	}
	if err := p.decodeBRC121BEEF(beef); err != nil {
		return nil, err
	}
	p.client = client
	p.binding = binding
	scope, _ := ctx.Value(sidecarPaymentKey{}).(sidecarPaymentRequest)
	p.generation = scope.generation
	txid := p.txid.String()
	// The early lookup preserves price validation order. Only the lookup
	// under the transaction claim can authorize recovery.
	kept, _, _ := b.journal.lookup(txid)
	checkedPrice := brc121RecoveryPrice(kept, binding, price)
	if err := p.checkBRC121Price(checkedPrice); err != nil {
		return nil, err
	}
	if err := b.checkDerivation(ctx, p); err != nil {
		return nil, err
	}
	if err := verifyDirectPaymentInputs(p.tx); err != nil {
		return nil, brc121Refuse(codeBRC121Unverifiable, "the payment inputs could not be verified", err)
	}
	if err := b.verifyProofs(ctx, p.atomic); err != nil {
		return nil, err
	}
	// One transaction pays for one request, on every payment path
	// (payment_replay.go); the claim is kept only for a recorded payment.
	switch pg.replays.claim(p.txid) {
	case replayAccepted:
		return nil, brc121ReplayRefusal(p.txid.String())
	case replayInFlight:
		return nil, errBRC121Kept(p.txid.String(), "another request is still checking it")
	case replayFull:
		kept, found, err := b.journal.lookup(txid)
		if err != nil {
			return nil, errBRC121Kept(txid, "the payment journal could not read its record", err)
		}
		if found && !kept.recoversRequest(binding) {
			return nil, brc121ReplayRefusal(txid)
		}
		return nil, &brc121Refusal{status: http.StatusServiceUnavailable, code: codeBRC121Busy,
			msg: "payment replay protection is full; retry the same transaction after capacity expires", retryAfter: errPaymentReplayFull.retryAfter,
			cause: errPaymentReplayFull}
	}
	recorded := false
	defer func() { pg.replays.end(p.txid, recorded) }()
	if b.afterClaim != nil {
		b.afterClaim()
	}
	kept, wasKept, journalErr := b.journal.lookup(txid)
	if journalErr != nil {
		return nil, errBRC121Kept(txid, "the payment journal could not read its record", journalErr)
	}
	if wasKept && !kept.recoversRequest(binding) {
		return nil, brc121ReplayRefusal(txid)
	}
	if current := brc121RecoveryPrice(kept, binding, price); current != checkedPrice {
		if err := p.checkBRC121Price(current); err != nil {
			return nil, err
		}
	}
	if err := b.keep(ctx, p); err != nil {
		if errors.Is(err, errBRC121BindingMismatch) {
			return nil, brc121ReplayRefusal(p.txid.String())
		}
		return nil, errBRC121Unrecorded(p.txid.String(), "the payment journal could not reserve it", err)
	}
	held, err := b.walletHolds(ctx, p.txid.String())
	if err != nil {
		return nil, errBRC121Kept(p.txid.String(), "the node wallet could not read its records", err)
	}
	if held {
		if wasKept && kept.Recording && kept.Binding != "" && kept.Binding == binding {
			// The payment is used before its service: the entry goes first.
			if err := b.dropSynced(p.txid.String()); err != nil {
				return nil, errBRC121Kept(p.txid.String(), "the payment journal could not mark it used", err)
			}
			recorded = true
			// The recorded payment was not counted when its delete failed
			// (the count comes after the delete); the sweep skips counting a
			// payment the wallet holds. This is the one place it is served.
			countBRC121Payment(p)
			return brc121Receipt(p, b.now()), nil
		}
		b.drop(p.txid.String())
		return nil, brc121Refuse(codeBRC121Replayed, fmt.Sprintf("payment %s is already in the node wallet", p.txid))
	}

	final, err := pg.brc121Network(ctx, p, wasKept)
	if err != nil {
		if errors.Is(err, errPaymentDuplicateWithoutRecovery) {
			b.drop(p.txid.String())
			return nil, brc121ReplayRefusal(p.txid.String())
		}
		if final {
			b.drop(p.txid.String())
			return nil, brc121Refuse(codeBRC121NotAccepted, "the network refused payment "+p.txid.String(), err)
		}
		return nil, errBRC121Kept(p.txid.String(), "the network outcome is not final", err)
	}
	if b.recordAccepted != nil {
		b.recordAccepted(p.txid.String())
	}
	if b.beforeRecord != nil {
		if err := b.beforeRecord(); err != nil {
			return nil, errBRC121Kept(p.txid.String(), "the payment could not yet be recorded", err)
		}
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), brc121RecordTimeout)
	defer cancel()
	if err := b.journal.markRecording(txid); err != nil {
		return nil, errBRC121Kept(txid, "the payment could not yet be recorded", err)
	}
	if err := b.record(rctx, p); err != nil {
		return nil, errBRC121Kept(p.txid.String(), "the node wallet did not record it", err)
	}
	// The payment is used before its service: the synced delete comes before
	// the paid handler runs. A failed delete leaves the entry, so the retry
	// recovers the recorded payment once; it does not claim the txid.
	if err := b.dropSynced(p.txid.String()); err != nil {
		return nil, errBRC121Kept(p.txid.String(), "the payment journal could not mark it used", err)
	}
	recorded = true
	countBRC121Payment(p)
	return brc121Receipt(p, b.now()), nil
}

func brc121RecoveryPrice(kept *brc121Entry, binding string, price int) int {
	if kept != nil && kept.Binding != "" && kept.Binding == binding && kept.Price > 0 {
		return kept.Price
	}
	return price
}

func brc121Receipt(p *brc121Payment, now time.Time) *X402Receipt {
	vout := int(p.vout)
	return &X402Receipt{
		TxID:         p.txid.String(),
		Satoshis:     int(p.sats),
		Timestamp:    now.Unix(),
		outputs:      paidOutputs(p.tx),
		indexed:      indexedPaidOutputs(p.tx),
		totals:       paidTotals(p.tx),
		nodeCoverage: p.sats,
		nodeOutput:   &vout,
	}
}

func brc121ReplayRefusal(txid string) error {
	return brc121Refuse(codeBRC121Replayed, "payment "+txid+" was already used: one transaction pays for one request")
}

// verifyProofs refuses a BEEF whose proofs do not verify against this node's
// headers (spv.Validator.ValidateBEEF, as /wallet/internalize checks it).
// ValidateBEEF checks the BEEF's structure and merkle roots, not scripts:
// verifyDirectPaymentInputs runs the subject's, and the toolbox runs every
// unmined transaction's when it records the payment
// (internalize.go:111-130). A BEEF with no proof at all is refused too: the
// toolbox's own verification of it (internalize.go:98-104) fails, so the
// wallet could never record it.
func (b *brc121Gate) verifyProofs(ctx context.Context, atomic []byte) error {
	res, err := b.validator.ValidateBEEF(ctx, atomic)
	if err != nil || res == nil || !res.Valid || res.Confidence == spv.ConfidenceInvalid || res.Confidence == spv.ConfidenceUnconfirmed {
		detail := "no result"
		if err != nil {
			detail = err.Error()
		} else if res != nil {
			detail = res.Message
		}
		return &brc121Refusal{status: http.StatusPaymentRequired, code: codeBRC121Unverifiable,
			msg: "the payment's BEEF does not verify against this node's headers", cause: err, detail: detail}
	}
	return nil
}

// walletHolds reports whether the node wallet already holds txid: the
// record InternalizeAction's isMerge reads (internalize.go:151-156), which
// ListTransactions filters the same transactions table by
// (storage/provider.go:1045-1048).
func (b *brc121Gate) walletHolds(ctx context.Context, txid string) (bool, error) {
	res, err := b.wallet.ListTransactions(ctx, wdk.ListTransactionsArgs{TxIDs: []string{txid}, Limit: 1}, brc121Originator)
	if err != nil {
		return false, err
	}
	return res != nil && (res.TotalTransactions > 0 || len(res.Transactions) > 0), nil
}

// brc121Network sends p to ARC in Extended Format (BRC-30), the format the
// X-Bsv-Payment path submits, built from the BEEF's source transactions,
// with its unconfirmed ancestors through one submit cap and time bound. The
// boolean reports a conclusive refusal; every other error leaves the payment
// for the sweep.
var (
	errPaymentDuplicateWithoutRecovery = errors.New("duplicate payment has no kept recovery record")
	errPaymentDuplicateUnconfirmed     = errors.New("duplicate payment was not confirmed by a status probe")
)

func (pg *PaymentGate) brc121Network(ctx context.Context, p *brc121Payment, recoverKept bool) (bool, error) {
	return pg.brc121NetworkSubmit(ctx, p, recoverKept, false)
}

func (pg *PaymentGate) brc121NetworkSubmit(ctx context.Context, p *brc121Payment, recoverKept, sweep bool) (bool, error) {
	resp, err := pg.brc121.submitPayment(ctx, pg.arcClient, p, sweep)
	if errors.Is(err, errDirectPaymentSubmitsBusy) {
		if sweep {
			return false, err
		}
		return false, errBRC121SubmitsBusy
	}
	if txrelay.IsMissingInputsSubmit(err) {
		verdict := pg.arcClient.ProbeStatusContext(ctx, p.txid.String())
		if verdict == nil {
			if recoverKept {
				return false, err
			}
			return true, err
		}
		if verdict.Status == "REJECTED" {
			return true, paymentNotAccepted("an exact-txid status probe reports the payment rejected")
		}
		if !recoverKept {
			return true, errPaymentDuplicateWithoutRecovery
		}
		resp, err = verdict, nil
	} else if txrelay.IsDuplicateSubmit(resp, err) {
		if !recoverKept {
			return true, errPaymentDuplicateWithoutRecovery
		}
		verdict := pg.arcClient.ProbeStatusContext(ctx, p.txid.String())
		if verdict == nil {
			if err == nil {
				err = errPaymentDuplicateUnconfirmed
			}
			return false, err
		}
		if verdict.Status == "REJECTED" {
			return true, paymentNotAccepted("an exact-txid status probe reports the payment rejected")
		}
		resp = verdict
	}
	if recoverKept && txrelay.IsDoubleSpendAttempt(resp) {
		if verdict := pg.arcClient.ProbeStatusContext(ctx, p.txid.String()); verdict != nil && verdict.Status == "REJECTED" {
			return true, paymentNotAccepted("an exact-txid status probe reports the payment rejected")
		}
	}
	if err != nil {
		return arcRefusedOutright(resp, err), err
	}
	if err := pg.checkPaymentDepth(resp, &p.txid); err != nil {
		return false, err
	}
	return false, nil
}

// record inserts p into the isolated earnings basket. The public derivation
// tuple is retained so an explicit withdrawal can ask the wallet signer for
// the child key without storing or exporting private key material.
func (b *brc121Gate) record(ctx context.Context, p *brc121Payment) error {
	return anvilwallet.InternalizeEarnings(ctx, b.wallet, p.atomic, p.vout,
		anvilwallet.EarningsDerivation{
			Protocol:     brc121Protocol,
			KeyID:        brc121KeyID(p.nonce, p.time),
			Counterparty: p.sender.ToDERHex(),
		}, brc121Description, []string{brc121Label}, brc121Originator)
}

// ARC's outright refusals of a transaction: its answers that this
// transaction will not be accepted as sent, so a payment refused with one is
// not kept for the sweep. Anything else (no answer, a timeout, a status
// still on its way, an error about the request rather than the
// transaction) may still end with the payment accepted, so it is kept.
//
// REJECTED is ARC's documented final transaction status. Orphan, double-spend
// attempt, unknown and stale-block statuses remain eligible to transition.
// ARCHTTPError.Refused owns the documented transaction-policy HTTP codes.
var arcRefusedStatuses = map[string]bool{"REJECTED": true}

// arcRefusedOutright reports whether ARC's answer (resp, or the error err
// from the submit) refuses the transaction outright.
func arcRefusedOutright(resp *txrelay.ARCResponse, err error) bool {
	var httpErr *txrelay.ARCHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Refused()
	}
	return resp != nil && arcRefusedStatuses[resp.Status]
}

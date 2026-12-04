package api

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// verifyDirectPayment handles the X-Bsv-Payment header: an Extended Format
// (BRC-30) transaction, as hex or base64, that pays the declared payees, with
// no challenge binding. It needs ARC: a node with no ARC client refuses every
// direct payment (errDirectPaymentUnavailable, payment_refusal.go). ctx is the
// request's context, which bounds the ARC submit (payment_submit.go).
func (pg *PaymentGate) verifyDirectPayment(ctx context.Context, paymentHeader string, payees []Payee) (*X402Receipt, error) {
	return pg.verifyDirectPaymentBound(ctx, paymentHeader, payees, "")
}

func (pg *PaymentGate) verifyDirectPaymentBound(ctx context.Context, paymentHeader string, payees []Payee, binding string) (receipt *X402Receipt, retErr error) {
	if !pg.directPaymentReplayAvailable() {
		return nil, errPaymentReplayUnavailable
	}
	if pg.arcClient == nil {
		return nil, errDirectPaymentUnavailable
	}
	releaseSlot, err := takePaymentSubmitSlot()
	if err != nil {
		return nil, err
	}
	defer releaseSlot()
	// Refuse an oversized header before decoding it (payment_bounds.go).
	if err := checkPaymentHeaderSize(HeaderBSVPayment, paymentHeader); err != nil {
		return nil, err
	}
	paymentHeader = strings.TrimSpace(paymentHeader)
	if paymentHeader == "" {
		return nil, errPaymentMalformed("empty payment header")
	}

	// Try to decode: hex first (most common), then base64
	txBytes, err := hex.DecodeString(paymentHeader)
	if err != nil {
		txBytes, err = base64.StdEncoding.DecodeString(paymentHeader)
		if err != nil {
			txBytes, err = base64.RawStdEncoding.DecodeString(paymentHeader)
			if err != nil {
				return nil, errPaymentMalformed("cannot decode payment: not valid hex or base64")
			}
		}
	}

	tx, err := transaction.NewTransactionFromBytes(txBytes)
	if err != nil {
		return nil, errPaymentMalformed("invalid transaction in payment header", err)
	}

	txHash := tx.TxID()
	txid := txHash.String()
	if pg.brc121 != nil {
		held, err := pg.brc121.walletHolds(ctx, txid)
		if err != nil {
			return nil, paymentOutcomeUncertain("the node wallet could not check whether this payment was already used")
		}
		if held {
			return nil, errPaymentReplayed(txid)
		}
	}
	previous, recordedPayees, mismatch, found := pg.recoveries.lookup(*txHash, binding)
	if mismatch {
		return nil, errPaymentReplayed(txid)
	}
	if !found {
		// With no recovery, the current payees apply before recovery capacity,
		// exactly as they did before recovery records existed.
		if _, err := matchPayees(tx, payees); err != nil {
			return nil, err
		}
		var full bool
		previous, recordedPayees, mismatch, full = pg.recoveries.begin(*txHash, binding, payees)
		if mismatch {
			return nil, errPaymentReplayed(txid)
		}
		if full {
			switch pg.claimDirectReplay(*txHash) {
			case replayAccepted, replayInFlight:
				return nil, errPaymentReplayed(txid)
			case replayClaimed:
				pg.finishDirectReplay(*txHash, false)
			case replayUnavailable:
				return nil, errPaymentReplayUnavailable
			}
			return nil, errPaymentReplayFull
		}
	}
	defer func() { pg.recoveries.finish(*txHash, retryablePaymentRefusal(retErr)) }()

	// A retry is checked against the payees recorded when this node first told
	// the payer to retry. A first use still checks the current payees.
	totalPaid, err := matchPayees(tx, recordedPayees)
	if err != nil {
		return nil, err
	}

	// One transaction pays for one request, on either payment path
	// (payment_replay.go). A same-binding collision is retryable while its
	// winner is still deciding whether the transaction paid.
	switch pg.claimDirectReplay(*txHash) {
	case replayAccepted:
		return nil, errPaymentReplayed(txid)
	case replayInFlight:
		return nil, paymentOutcomeUncertain("another request is still checking this payment")
	case replayFull:
		return nil, errPaymentReplayFull
	case replayUnavailable:
		return nil, errPaymentReplayUnavailable
	}
	accepted := false
	defer func() { pg.finishDirectReplay(*txHash, accepted) }()

	// Verify every input's script and signature against the source output the
	// client supplied (payment_direct_verify.go), before ARC is asked. The
	// check proves the signatures match those outputs, not that the outputs
	// exist; ARC's answer below is what shows that.
	if err := verifyDirectPaymentInputs(tx); err != nil {
		return nil, fmt.Errorf("direct payment input verification failed: %w", err)
	}

	// Broadcast the payment: a direct payment has no challenge binding, so
	// only the network's acceptance shows that its inputs exist and are
	// unspent. The submit is bounded in time and in number
	// (payment_submit.go).
	arcResp, err := submitPaymentWithSlot(ctx, pg.arcClient, txBytes)
	switch {
	case txrelay.IsMissingInputsSubmit(err):
		verdict := pg.arcClient.ProbeStatusContext(ctx, txid)
		if verdict == nil {
			if previous != nil {
				return nil, previous
			}
			return nil, err
		}
		if verdict.Status == "REJECTED" {
			return nil, paymentNotAccepted("an exact-txid status probe reports the payment rejected")
		}
		if previous == nil {
			return nil, errPaymentReplayed(txid)
		}
		arcResp = verdict
	case txrelay.IsDuplicateSubmit(arcResp, err):
		if previous == nil {
			return nil, errPaymentReplayed(txid)
		}
		arcResp = pg.arcClient.ProbeStatusContext(ctx, txid)
		if arcResp == nil {
			return nil, previous
		}
		if arcResp.Status == "REJECTED" {
			return nil, paymentNotAccepted("an exact-txid status probe reports the payment rejected")
		}
	case err != nil:
		if previous != nil && !paymentSubmitIsAmbiguous(err) {
			return nil, paymentNotAccepted("ARC conclusively refused a recovered payment transaction")
		}
		return nil, ambiguousPaymentSubmit(err)
	}
	if previous != nil && txrelay.IsDoubleSpendAttempt(arcResp) {
		if verdict := pg.arcClient.ProbeStatusContext(ctx, txid); verdict != nil && verdict.Status == "REJECTED" {
			return nil, paymentNotAccepted("an exact-txid status probe reports the payment rejected")
		}
	}
	if arcResp.Status == "REJECTED" {
		return nil, paymentNotAccepted("an exact-txid status probe reports the payment rejected")
	}
	if err := checkARCAcceptance(arcResp, txHash); err != nil {
		return nil, err
	}
	if err := pg.checkPaymentFinality(arcResp, txHash); err != nil {
		return nil, err
	}
	accepted = true

	return &X402Receipt{
		TxID:      txid,
		Satoshis:  totalPaid,
		Timestamp: time.Now().Unix(),
		outputs:   paidOutputs(tx),
		indexed:   indexedPaidOutputs(tx),
		totals:    paidTotals(tx),
	}, nil
}

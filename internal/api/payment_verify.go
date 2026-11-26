package api

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// verifyDirectPayment handles the X-Bsv-Payment header: an Extended Format
// (BRC-30) transaction, as hex or base64, that pays the declared payees, with
// no challenge binding. It needs ARC: a node with no ARC client refuses every
// direct payment (errDirectPaymentUnavailable, payment_refusal.go). ctx is the
// request's context, which bounds the ARC submit (payment_submit.go).
func (pg *PaymentGate) verifyDirectPayment(ctx context.Context, paymentHeader string, payees []Payee) (*X402Receipt, error) {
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
		return nil, errPaymentMalformed("invalid transaction in payment header: " + err.Error())
	}

	// Verify every payee has its own output.
	totalPaid, err := matchPayees(tx, payees)
	if err != nil {
		return nil, err
	}

	// One transaction pays for one request, on either payment path
	// (payment_replay.go). The claim is released on every return, and kept
	// only for an accepted payment.
	txHash := tx.TxID()
	txid := txHash.String()
	switch pg.replays.claim(*txHash) {
	case replayAccepted, replayInFlight:
		return nil, errPaymentReplayed(txid)
	case replayFull:
		return nil, errPaymentReplayFull
	}
	accepted := false
	defer func() { pg.replays.end(*txHash, accepted) }()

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
	if err != nil {
		return nil, ambiguousPaymentSubmit(err)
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
	}, nil
}

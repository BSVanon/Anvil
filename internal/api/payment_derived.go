package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

const directPaymentOriginator = "direct-payment"

var errDirectEarningNeedsScan = errors.New("direct payment needs confirmed scanner BEEF")

// errIssuedScriptUsed refuses a transaction paying a script that already
// admitted another payment. It is a plain error, so the payer sees the same
// refusal as for a script this node never issued for the request.
var errIssuedScriptUsed = errors.New("the issued payment script already admitted another payment")

type directEarning struct {
	derivation anvilwallet.EarningsDerivation
	index      uint32
	satoshis   uint64
	record     anvilwallet.PaymentScript
	unissued   bool
}

func (pg *PaymentGate) issueDirectPayees(r *http.Request, payees []Payee) ([]Payee, error) {
	if pg.wallet == nil || pg.paymentScripts == nil {
		return payees, nil
	}
	issued := clonePayees(payees)
	for i := range issued {
		if issued[i].Role != "infrastructure" {
			continue
		}
		var nonce [24]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, err
		}
		keyID := base64.RawURLEncoding.EncodeToString(nonce[:]) + " direct"
		forSelf := true
		derived, err := pg.wallet.GetPublicKey(r.Context(), sdk.GetPublicKeyArgs{
			EncryptionArgs: sdk.EncryptionArgs{
				ProtocolID:   brc121Protocol,
				KeyID:        keyID,
				Counterparty: sdk.Counterparty{Type: sdk.CounterpartyTypeSelf},
			},
			ForSelf: &forSelf,
		}, directPaymentOriginator)
		if err != nil || derived == nil || derived.PublicKey == nil {
			return nil, errors.New("wallet could not derive a direct payment key")
		}
		address, err := bsvscript.NewAddressFromPublicKey(derived.PublicKey, chainnet.Active().MainnetAddresses())
		if err != nil {
			return nil, err
		}
		lock, err := p2pkh.Lock(address)
		if err != nil {
			return nil, err
		}
		scriptHex := hex.EncodeToString(*lock)
		record := anvilwallet.PaymentScript{
			Binding: paymentRequestBinding(r), ScriptHex: scriptHex,
			Protocol: brc121Protocol, KeyID: keyID, Counterparty: "self",
			ExpiresAt: time.Now().Add(anvilwallet.PaymentChallengeTTL).Unix(),
		}
		if err := pg.paymentScripts.Save(record, time.Now()); err != nil {
			return nil, err
		}
		issued[i].LockingScriptHex = scriptHex
	}
	return issued, nil
}

func (pg *PaymentGate) directPaymentPayees(
	paymentHeader string,
	payees []Payee,
	binding string,
) ([]Payee, *directEarning, error) {
	if pg.wallet == nil || pg.paymentScripts == nil {
		return payees, nil, nil
	}
	_, tx, err := decodeDirectPaymentHeader(paymentHeader)
	if err != nil {
		return nil, nil, err
	}
	records, err := pg.paymentScripts.ActiveForBinding(binding, time.Now())
	if err != nil {
		return nil, nil, paymentOutcomeUncertain("issued payment scripts could not be read")
	}
	txid := tx.TxID().String()
	resolved := clonePayees(payees)
	for i := range resolved {
		if resolved[i].Role != "infrastructure" {
			continue
		}
		for _, record := range records {
			// A script admits one payment: once another transaction is
			// admitted, or being decided, it matches nothing at the gate.
			if record.ConsumedTxID != "" && record.ConsumedTxID != txid {
				continue
			}
			index, sats, ok := paidOutputIndex(tx, record.ScriptHex, resolved[i].AmountSats)
			if !ok {
				continue
			}
			resolved[i].LockingScriptHex = record.ScriptHex
			return resolved, &directEarning{
				derivation: anvilwallet.EarningsDerivation{
					Protocol: record.Protocol, KeyID: record.KeyID, Counterparty: record.Counterparty,
				},
				index: index, satoshis: sats,
				record: record,
			}, nil
		}
		if !pg.legacyFixedPayee {
			return nil, nil, fmt.Errorf("no distinct output pays %d sats to infrastructure payee", resolved[i].AmountSats)
		}
		index, sats, ok := paidOutputIndex(tx, resolved[i].LockingScriptHex, resolved[i].AmountSats)
		if !ok {
			_, matchErr := matchPayees(tx, payees)
			return nil, nil, matchErr
		}
		legacyRecord := anvilwallet.CheckedLegacyPayment(resolved[i].LockingScriptHex, txid, index, time.Now())
		return resolved, &directEarning{
			derivation: anvilwallet.EarningsDerivation{
				Protocol: legacyRecord.Protocol, KeyID: legacyRecord.KeyID, Counterparty: legacyRecord.Counterparty,
			},
			index: index, satoshis: sats, record: legacyRecord, unissued: true,
		}, nil
	}
	return resolved, nil, nil
}

func paidOutputIndex(tx *transaction.Transaction, scriptHex string, minimum int) (uint32, uint64, bool) {
	script, err := hex.DecodeString(scriptHex)
	if err != nil || minimum < 0 {
		return 0, 0, false
	}
	for index, out := range tx.Outputs {
		if out.LockingScript != nil && out.Satoshis >= uint64(minimum) && bytes.Equal(*out.LockingScript, script) {
			return uint32(index), out.Satoshis, true
		}
	}
	return 0, 0, false
}

func decodeDirectPaymentHeader(paymentHeader string) ([]byte, *transaction.Transaction, error) {
	if err := checkPaymentHeaderSize(HeaderBSVPayment, paymentHeader); err != nil {
		return nil, nil, err
	}
	paymentHeader = strings.TrimSpace(paymentHeader)
	if paymentHeader == "" {
		return nil, nil, errPaymentMalformed("empty payment header")
	}
	txBytes, err := hex.DecodeString(paymentHeader)
	if err != nil {
		txBytes, err = base64.StdEncoding.DecodeString(paymentHeader)
		if err != nil {
			txBytes, err = base64.RawStdEncoding.DecodeString(paymentHeader)
			if err != nil {
				return nil, nil, errPaymentMalformed("cannot decode payment: not valid hex or base64")
			}
		}
	}
	tx, err := transaction.NewTransactionFromBytes(txBytes)
	if err != nil {
		return nil, nil, errPaymentMalformed("invalid transaction in payment header", err)
	}
	return txBytes, tx, nil
}

func (pg *PaymentGate) recordDirectEarning(ctx context.Context, tx *transaction.Transaction, earning *directEarning) error {
	if err := pg.paymentScripts.MarkPending(earning.record, tx.TxID().String(), earning.index); err != nil {
		return fmt.Errorf("record accepted payment outpoint: %w", err)
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return fmt.Errorf("%w: %v", errDirectEarningNeedsScan, err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		return fmt.Errorf("build atomic payment BEEF: %w", err)
	}
	if err := anvilwallet.InternalizeEarnings(ctx, pg.wallet, atomic, earning.index,
		earning.derivation, "Direct payment", nil, directPaymentOriginator); err != nil {
		return err
	}
	return pg.paymentScripts.Complete(earning.record, tx.TxID().String(), earning.index)
}

// keepCheckedLegacyPayment records a checked fixed-address payment's outpoint
// and signing data durably before the network sees it. The node's own script
// is otherwise filled into bond and default by the scanner, so without the
// record a stop after the network accepted the payment would route the coin
// there.
func (pg *PaymentGate) keepCheckedLegacyPayment(earning *directEarning) error {
	if earning == nil || !earning.unissued {
		return nil
	}
	switch err := pg.paymentScripts.Save(earning.record, time.Now()); {
	case err == nil:
		return nil
	case errors.Is(err, anvilwallet.ErrLegacyPaymentsFull):
		return legacyPaymentsFull()
	default:
		return paymentOutcomeUncertain("the checked payment could not be recorded")
	}
}

// legacyPaymentsFull refuses a checked fixed-address payment, unsent, while
// the node holds as many pending ones as it keeps. Offers of issued scripts
// are counted apart and still succeed.
func legacyPaymentsFull() error {
	return &paymentRefusal{
		code:       codePaymentRecording,
		msg:        "the node cannot record another fixed-address payment now; the transaction was not sent, so retry it later or pay a fresh offer",
		retryAfter: directPaymentBusyRetry,
		detail:     "pending checked legacy payments are at their cap",
	}
}

// forgetRefusedLegacyPayment deletes a checked fixed-address payment's record
// only when the network conclusively refused the transaction. An accepted or
// uncertain outcome keeps it, so the scanner puts the coin in earnings.
func (pg *PaymentGate) forgetRefusedLegacyPayment(earning *directEarning, outcome error) {
	if earning == nil || !earning.unissued || outcome == nil || !paymentConclusivelyRefused(outcome) {
		return
	}
	if err := pg.paymentScripts.Forget(earning.record, earning.record.PendingTxID, earning.record.PendingVout); err != nil {
		pg.logger.Error("a refused checked payment's record could not be removed")
	}
}

// paymentConclusivelyRefused reports a refusal that shows the network did
// not take the transaction: ARC's REJECTED or outright refusal, or an ARC
// HTTP refusal returned as is (a policy refusal, or missing inputs with no
// status verdict). Uncertain, not-final, replayed and too-old answers are
// not; the transaction may exist on chain.
func paymentConclusivelyRefused(err error) bool {
	var refusal *paymentRefusal
	if errors.As(err, &refusal) {
		return refusal.code == codePaymentNotAccepted
	}
	var arcErr *txrelay.ARCHTTPError
	return errors.As(err, &arcErr) && arcErr.Refused()
}

// claimIssuedScript claims an issued script for txid. The same transaction
// can claim it again on a retry; another one is refused, and a store that
// cannot answer leaves the payment to be retried.
func (pg *PaymentGate) claimIssuedScript(earning *directEarning, txid string) error {
	if earning == nil || earning.unissued {
		return nil
	}
	switch err := pg.paymentScripts.Claim(earning.record, txid); {
	case err == nil:
		return nil
	case errors.Is(err, anvilwallet.ErrPaymentScriptUsed):
		return errIssuedScriptUsed
	default:
		return paymentOutcomeUncertain("the issued payment script could not be claimed")
	}
}

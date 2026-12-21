package api

import (
	"errors"
	"net/http"
	"os"
	"strconv"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// settleBRC105 owns the recovery record while it claims, inserts and consumes
// the payment. A background pass and a client retry cannot insert together.
func (pg *PaymentGate) settleBRC105(w http.ResponseWriter, r *http.Request, next http.HandlerFunc,
	payment *brc105PaymentEnvelope, identityTag, identityHex string, txid chainhash.Hash,
	tx *transaction.Transaction, atomicBEEF []byte, name string, retry bool) {
	store := pg.brc105.recovery
	var record brc105RecoveryRecord
	if retry {
		var taken bool
		var err error
		record, taken, err = store.take(name)
		if errors.Is(err, os.ErrNotExist) {
			if replayUsedBRC105Result(w, r) {
				return
			}
			writeBRC105ClaimRefusal(w, errBRC105PrefixUnknown)
			return
		}
		if err != nil || !taken {
			if err == nil && sidecarRequestOf(r).binding == "" && pg.replays.isInFlight(txid) {
				writeBRC105InFlight(w)
				return
			}
			writeBRC105InsertionUncertain(w)
			return
		}
		defer store.release(name)
		if record.expired(store.now()) || !record.matchesRequest(r) ||
			!pg.brc105.prefixes.claimedBy(payment.DerivationPrefix, identityTag, txid.String()) {
			writeBRC105ClaimRefusal(w, errBRC105PrefixUnknown)
			return
		}
	}
	if !record.Inserted && !pg.admitBRC105BEEF(w, r, payment.DerivationPrefix, txid.String(), atomicBEEF, name) {
		return
	}
	if !retry {
		binding := brc105BindingOf(r)
		record = brc105RecoveryRecord{
			TxID: txid.String(), BEEF: atomicBEEF, Price: pg.requestPrice(r),
			Request: brc105RecoveryBinding(r), Scope: binding.scope,
			Generation: sidecarRequestOf(r).generation,
		}
		var ok bool
		name, record, ok = pg.keepBRC105Payment(w, r, payment.DerivationPrefix, identityTag, record,
			anvilwallet.EarningsDerivation{Protocol: brc121Protocol,
				KeyID: payment.DerivationPrefix + " " + payment.DerivationSuffix, Counterparty: identityHex})
		if !ok {
			return
		}
		defer store.release(name)
	}
	keepRecord := false
	defer func() {
		if !keepRecord && !retry {
			store.remove(name)
		}
	}()
	if !retry {
		if err := pg.brc105.prefixes.claim(payment.DerivationPrefix, identityTag, txid.String()); err != nil {
			if errors.Is(err, errBRC105PrefixUsed) && replayUsedBRC105Result(w, r) {
				return
			}
			writeBRC105ClaimRefusal(w, err)
			return
		}
	}
	claimFinished := retry // a kept claim is released only if the wallet refuses the payment
	releaseAttempted := false
	releaseClaim := func() bool {
		if claimFinished {
			return true
		}
		if releaseAttempted {
			return false
		}
		releaseAttempted = true
		if err := pg.brc105.prefixes.release(payment.DerivationPrefix, txid.String()); err != nil {
			pg.logger.Error("BRC-105 payment claim release failed")
			return false
		}
		claimFinished = true
		return true
	}
	defer func() { _ = releaseClaim() }()
	switch pg.claimDirectReplay(txid) {
	case replayAccepted:
		_ = releaseClaim()
		writeCodedError(w, http.StatusConflict, "ERR_PAYMENT_REPLAYED", "The payment transaction was already used.")
		return
	case replayInFlight:
		_ = releaseClaim()
		writeBRC105InFlight(w)
		return
	case replayFull:
		_ = releaseClaim()
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_REPLAY_FULL", "The payment replay store is full.")
		return
	case replayUnavailable:
		_ = releaseClaim()
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_REPLAY_UNAVAILABLE", "The payment replay store is unavailable.")
		return
	}
	replayFinished := false
	defer func() {
		if !replayFinished {
			pg.finishDirectReplay(txid, false)
		}
	}()
	insertion := brc105Inserted
	if !record.Inserted {
		insertion = pg.insertBRC105Payment(r.Context(), txid.String(), atomicBEEF, record.Derivation, retry)
	}
	switch insertion {
	case brc105Refused:
		pg.finishDirectReplay(txid, false)
		replayFinished = true
		store.remove(name)
		claimFinished = false // a refused payment frees its prefix, even on a retry
		if !releaseClaim() {
			writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_RECORDING", "The payment claim could not be released.")
			return
		}
		writeCodedError(w, http.StatusBadRequest, "ERR_PAYMENT_FAILED", "The node wallet did not accept the BRC-105 payment.")
		return
	case brc105Uncertain:
		pg.finishDirectReplay(txid, false)
		replayFinished = true
		claimFinished, keepRecord = true, true // the same transaction retries, or a retry pass inserts it
		writeBRC105InsertionUncertain(w)
		return
	}
	claimFinished = true
	req, _ := r.Context().Value(paidResultKey{}).(*paidResultRequest)
	defer req.finishInFlight()
	if err := req.consumeBRC105(pg.brc105, name, payment, txid.String(), tx); err != nil {
		keepRecord = true
		_ = store.markInserted(name, record)
		writeBRC105InsertionUncertain(w)
		return
	}
	keepRecord = true // already consumed
	pg.finishDirectReplay(txid, true)
	replayFinished = true
	paidInt := int(tx.Outputs[0].Satoshis)
	w.Header().Set(headerBRC105Paid, strconv.Itoa(paidInt))
	receipt := brc105Receipt(txid.String(), paidInt, tx)
	countBRC105Payment(paidInt)
	pg.sidecarEvents.Load().RecordPayment(r, paidInt, receipt.TxID)
	pg.servePaidResult(w, r, next, receipt, paymentMethodBRC105)
}

func writeBRC105InFlight(w http.ResponseWriter) {
	writeCodedError(w, http.StatusConflict, "ERR_PAYMENT_OUTCOME_UNCERTAIN", "The payment transaction is already being checked.")
}

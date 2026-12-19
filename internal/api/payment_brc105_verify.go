package api

import (
	"context"
	"net/http"
)

// brc105BEEFVerifier is implemented by the node wallet's handle
// (internal/wallet beef_verify.go): the SPV check the toolbox runs at
// insertion, against the node's own headers.
type brc105BEEFVerifier interface {
	VerifyAtomicBEEF(ctx context.Context, atomic []byte) (bool, error)
}

// admitBRC105BEEF verifies the payment's Atomic BEEF before anything is
// recorded: a transaction whose proofs do not check out against this node's
// headers is refused (400, the existing shape) and nothing of it is kept, so
// the same payment can be presented again once it verifies; on a retry, whose
// earlier attempt left a claim and a record, those are released as a
// conclusive wallet refusal releases them. When the header store cannot
// answer, the payment is neither kept nor refused (503). A wallet handle
// without the verifier (test doubles) leaves the verdict to the insertion.
// Reports whether the request goes on.
func (pg *PaymentGate) admitBRC105BEEF(w http.ResponseWriter, r *http.Request, prefix, txid string, atomic []byte, kept string) bool {
	verifier, ok := pg.brc105.wallet.(brc105BEEFVerifier)
	if !ok {
		return true
	}
	valid, err := verifier.VerifyAtomicBEEF(r.Context(), atomic)
	if err != nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_RECORDING", "The BRC-105 payment proofs could not be checked; retry the same transaction.")
		return false
	}
	if valid {
		return true
	}
	if kept != "" {
		pg.brc105.recovery.remove(kept)
		if err := pg.brc105.prefixes.release(prefix, txid); err != nil {
			pg.logger.Error("BRC-105 payment claim release failed")
			writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAYMENT_RECORDING", "The payment claim could not be released.")
			return false
		}
	}
	writeCodedError(w, http.StatusBadRequest, "ERR_PAYMENT_FAILED", "The BRC-105 transaction's merkle proofs do not verify against this node's headers.")
	return false
}

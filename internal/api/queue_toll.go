package api

import (
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"

	"github.com/BSVanon/Anvil/internal/capbox"
)

// paidQueueSend invokes the shared payment gate only for a live paid queue.
// Capability queues keep their secret-only path, and an unavailable paid
// queue is refused before any payment work begins.
func (s *Server) paidQueueSend(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		store := s.queueStore()
		if store == nil || !store.PaidQueueActive(r.PathValue("id")) {
			next(w, r)
			return
		}
		if s.paymentGate == nil || s.paymentGate.priceForPath(r.URL.Path) <= 0 {
			writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAID_QUEUE_UNAVAILABLE", "This node cannot take the paid queue fee.")
			return
		}
		// BRC-105 needs optional BRC-31 authentication before the payment
		// gate. Apply it only after recognizing a live paid queue, so an
		// ordinary capability send never enters auth middleware or its logs.
		s.optionalPaidBRC31(s.paymentGate.Middleware(next))(w, r)
	}
}

// handleQueueQuote returns one short-lived, one-use instruction. It is public
// and free; its own store limiters bound draining by queue and client address.
func (s *Server) handleQueueQuote(w http.ResponseWriter, r *http.Request) {
	store := s.queueStore()
	if store == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_QUEUES_DISABLED", "Capability queues are not enabled on this node.")
		return
	}
	path := "/q/" + r.PathValue("id")
	if s.paymentGate == nil || s.paymentGate.priceForPath(path) <= 0 {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_PAID_QUEUE_UNAVAILABLE", "This node cannot take the paid queue fee.")
		return
	}
	quote, err := store.Quote(r.PathValue("id"), rateLimitKey(clientIP(r,
		s.messageboxLimiter.trustProxy, s.messageboxLimiter.trustHops)))
	if err != nil {
		s.writeQueueQuoteError(w, err)
		return
	}
	answer := map[string]any{
		"status": "success", "quote_id": quote.ID, "expires_at": quote.ExpiresAt,
		"node_fee_sats": s.paymentGate.priceForPath(path), "toll_sats": quote.TollSats,
	}
	if len(quote.Script) > 0 {
		answer["locking_script_hex"] = hex.EncodeToString(quote.Script)
	}
	writeJSON(w, http.StatusOK, answer)
}

func (s *Server) writeQueueQuoteError(w http.ResponseWriter, err error) {
	var limited *capbox.QuoteLimitedError
	switch {
	case errors.Is(err, capbox.ErrRefused):
		writeQueueRefused(w)
	case errors.Is(err, capbox.ErrTollPoolEmpty):
		writeCodedError(w, http.StatusConflict, "ERR_TOLL_POOL_EMPTY", "The queue owner's toll pool is empty.")
	case errors.As(err, &limited):
		w.Header().Set("Retry-After", strconv.FormatInt(limited.RetryAfter, 10))
		writeCodedError(w, http.StatusTooManyRequests, "ERR_RATE_LIMITED", "Too many toll quotes. Please retry later.")
	case errors.Is(err, capbox.ErrTollScriptInvalid):
		writeCodedError(w, http.StatusConflict, "ERR_TOLL_SCRIPT_INVALID", "The toll pool contains an invalid locking script.")
	default:
		s.logger.Error("queue quote failed", "error", err)
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The toll quote could not be created.")
	}
}

func verifiedOutputs(r *http.Request) []capbox.PaidOutput {
	payment, _ := r.Context().Value(verifiedPaymentKey{}).(*verifiedPayment)
	if payment == nil {
		return nil
	}
	outputs := make([]capbox.PaidOutput, 0, len(payment.indexed))
	for _, out := range payment.indexed {
		outputs = append(outputs, capbox.PaidOutput{Index: out.index, Script: out.script, Satoshis: out.satoshis})
	}
	return outputs
}

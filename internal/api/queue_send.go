package api

import (
	"encoding/hex"
	"errors"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// The public queue send: POST /q/{id}, no login. The secret travels in a
// header so it never lands in an access log's request line.
const (
	queueSecretHeader    = "X-Anvil-Capability"
	queueSignatureHeader = "X-Anvil-Sender-Signature" // hex BRC-77, secure-on-first-use queues
	queueTimeHeader      = "X-Anvil-Sender-Time"      // unix seconds covered by the signature
	queueQuoteHeader     = "X-Anvil-Quote"
	queueQuoteAuthHeader = "X-Bsv-Quote"

	// queueRefusedBody is the one answer for an unknown, malformed, revoked,
	// expired or suspended queue and for a wrong or missing secret. It is a
	// fixed byte string so every refusal is byte-identical.
	queueRefusedBody = `{"status":"error","code":"ERR_QUEUE_REFUSED","description":"The queue refused the message.","error":"The queue refused the message."}`
)

// queueCORS answers the preflight for the queue send route. It allows the
// queue headers the shared cors() helper does not list. The route never uses
// cookie credentials.
func queueCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		h.Set("Access-Control-Allow-Headers", corsPaidAllowedHeaders+", "+queueSecretHeader+", "+queueSignatureHeader+", "+queueTimeHeader+", "+queueQuoteHeader+", "+queueQuoteAuthHeader)
		h.Set("Access-Control-Expose-Headers", corsPaidExposedHeaders)
		h.Set("Cache-Control", "no-store")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// The route scans (x402 catalog, release props) read the wrapper calls in
// each Handle call, so both patterns spell them out. They share one limiter.
func (s *Server) registerQueueSendRoutes() {
	s.mux.Handle("POST /q/{id}", queueCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.paidQueueSend(s.handleQueueSend)))))
	s.mux.Handle("OPTIONS /q/{id}", queueCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handleQueueSend))))
	s.mux.Handle("POST /q/{id}/quote", queueCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handleQueueQuote))))
	s.mux.Handle("OPTIONS /q/{id}/quote", queueCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handleQueueQuote))))
}

// handleQueueSend stores the body in the queue owner's messagebox. The body
// is opaque text and is never read beyond its size and UTF-8 check. Nothing
// about the request (address, headers, secret, body) is logged or stored; the
// stored sender is the queue reference "queue:<id>".
func (s *Server) handleQueueSend(w http.ResponseWriter, r *http.Request) {
	store := s.queueStore()
	if store == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_QUEUES_DISABLED", "Capability queues are not enabled on this node.")
		return
	}
	body, ok := readQueueBody(w, r)
	if !ok {
		return
	}
	var signature []byte
	if raw := r.Header.Get(queueSignatureHeader); raw != "" {
		if decoded, decodeErr := hex.DecodeString(raw); decodeErr == nil {
			signature = decoded
		}
	}
	var receipt capbox.Receipt
	var err error
	if store.QueueMode(r.PathValue("id")) == capbox.ModePaid {
		// Only the payment gate's explicit mark admits a paid send; its
		// absence is never read as covered (nodeFeeVerified).
		feeOutput, verified := verifiedNodeFee(r)
		if !verified {
			queueSendsRefused.Inc()
			writeCodedError(w, http.StatusPaymentRequired, "ERR_PAYMENT_REQUIRED", "The node fee has not been paid.")
			return
		}
		receipt, err = store.SendPaid(capbox.PaidSendRequest{
			ID: r.PathValue("id"), TxID: verifiedTxID(r), QuoteID: queueQuoteID(r), Body: body,
			PaidOutputs: verifiedOutputs(r), NodeFeeOutput: feeOutput,
		})
	} else {
		receipt, err = store.Send(capbox.SendRequest{
			ID:        r.PathValue("id"),
			Secret:    r.Header.Get(queueSecretHeader),
			Body:      body,
			Signature: signature,
			Time:      r.Header.Get(queueTimeHeader),
		})
	}
	if err != nil {
		queueSendsRefused.Inc()
		s.writeQueueSendError(w, err)
		return
	}
	queueSendsAccepted.Inc()
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "messageId": receipt.MessageID})
}

// readQueueBody reads a send's body, up to one byte over the limit. On a read
// failure it counts the refusal, writes the answer and returns false.
func readQueueBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, capbox.MaxBodyBytes+1))
	if err == nil {
		return body, true
	}
	queueSendsRefused.Inc()
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeCodedError(w, http.StatusRequestEntityTooLarge, "ERR_MESSAGE_BODY_TOO_LARGE", "The message body exceeds 1 MiB.")
	} else {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_MESSAGE_BODY", "The message body could not be read.")
	}
	return nil, false
}

func queueQuoteID(r *http.Request) string {
	if quote := r.Header.Get(queueQuoteHeader); quote != "" {
		return quote
	}
	return r.Header.Get(queueQuoteAuthHeader)
}

func (s *Server) writeQueueSendError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, capbox.ErrRefused):
		writeQueueRefused(w)
	case errors.Is(err, capbox.ErrRateLimited):
		w.Header().Set("Retry-After", "1")
		writeCodedError(w, http.StatusTooManyRequests, "ERR_RATE_LIMITED", "Too many sends to this queue. Please retry later.")
	case errors.Is(err, capbox.ErrQueueFull):
		writeCodedError(w, http.StatusTooManyRequests, "ERR_QUEUE_FULL", "The queue is full until its owner acknowledges messages.")
	case errors.Is(err, capbox.ErrSenderSignature):
		writeCodedError(w, http.StatusForbidden, "ERR_SENDER_SIGNATURE_REQUIRED", "This queue needs a valid sender signature from its bound key.")
	case errors.Is(err, capbox.ErrBodyInvalid):
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_MESSAGE_BODY", "The message body must be non-empty UTF-8 text.")
	case errors.Is(err, capbox.ErrBodyTooLarge):
		writeCodedError(w, http.StatusRequestEntityTooLarge, "ERR_MESSAGE_BODY_TOO_LARGE", "The message body exceeds 1 MiB.")
	case errors.Is(err, capbox.ErrUnavailable):
		writeCodedError(w, http.StatusNotFound, "ERR_QUEUES_DISABLED", "Capability queues are not enabled on this node.")
	case errors.Is(err, capbox.ErrQuoteExpired):
		writeCodedError(w, http.StatusGone, "ERR_TOLL_QUOTE_EXPIRED", "The toll quote has expired.")
	case errors.Is(err, capbox.ErrQuoteUsed):
		writeCodedError(w, http.StatusConflict, "ERR_TOLL_QUOTE_USED", "The toll quote was already used.")
	case errors.Is(err, capbox.ErrQuoteInvalid):
		writeCodedError(w, http.StatusNotFound, "ERR_TOLL_QUOTE_INVALID", "The toll quote is unknown.")
	case errors.Is(err, capbox.ErrTollUnpaid):
		writeCodedError(w, http.StatusPaymentRequired, "ERR_TOLL_PAYMENT_REQUIRED", "The transaction does not pay the quoted toll script in full.")
	default:
		// The error only: never the queue, secret, body or client address.
		s.logger.Error("queue send failed", "error_class", netguard.ErrorClass(err))
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The message could not be stored.")
	}
}

// writeQueueRefused writes the one refusal. The headers set before it
// (CORS, Cache-Control) are the same for every send.
func writeQueueRefused(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(queueRefusedBody))
}

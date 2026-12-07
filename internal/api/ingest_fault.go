package api

import (
	"errors"
	"net/http"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// writeIngestFault answers a store fault from envelope ingest with a retryable
// 503 and reports true. Any other refusal returns false and is the caller's.
// The body is a fixed message; the underlying error is never exposed.
func writeIngestFault(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, envelope.ErrRulePinUnavailable):
		w.Header().Set("Retry-After", "1")
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_TOPIC_RULE_UNAVAILABLE", "The topic's rule could not be recorded. Try again.")
	case errors.Is(err, envelope.ErrStoreFault):
		w.Header().Set("Retry-After", "1")
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_STORE_UNAVAILABLE", "The envelope could not be stored. Try again.")
	default:
		return false
	}
	return true
}

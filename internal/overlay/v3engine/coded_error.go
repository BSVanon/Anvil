package v3engine

import (
	"errors"
	"net/http"

	declaredadmission "github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

var (
	ErrTopicMultipleMatches    = declaredadmission.ErrTopicMultipleMatches
	ErrTopicTxBEEFTooLarge     = declaredadmission.ErrTopicTxBEEFTooLarge
	ErrNetworkRejected         = declaredadmission.ErrNetworkRejected
	ErrNetworkDoubleSpend      = declaredadmission.ErrNetworkDoubleSpend
	ErrNetworkUnconfirmed      = declaredadmission.ErrNetworkUnconfirmed
	ErrNetworkStatusUnaccepted = declaredadmission.ErrNetworkStatusUnaccepted
)

// codedError matches the operator API's stable refusal shape for an explicit,
// retry-after-capacity condition on a public overlay route.
type SubmitRefusal struct {
	HTTPStatus  int    `json:"-"`
	Status      string `json:"status"`
	Code        string `json:"code"`
	Description string `json:"description"`
	Error       string `json:"error"`
	RetryAfter  string `json:"-"`
}

// DeclaredSubmitRefusal is the one mapping shared by both overlay submit
// routes. Descriptions are fixed and contain no upstream or internal detail.
func DeclaredSubmitRefusal(err error) (SubmitRefusal, bool) {
	var refusal SubmitRefusal
	switch {
	case errors.Is(err, sidecar.ErrFilterUnavailable):
		refusal = SubmitRefusal{HTTPStatus: http.StatusServiceUnavailable, Code: sidecar.FilterUnavailableCode, Description: sidecar.FilterUnavailableMessage, RetryAfter: "3"}
	case errors.Is(err, ErrDeclaredStorageFull):
		refusal = SubmitRefusal{HTTPStatus: http.StatusInsufficientStorage, Code: "topic_storage_full", Description: "Declared topic storage quota is full."}
	case errors.Is(err, ErrTopicMultipleMatches):
		refusal = SubmitRefusal{HTTPStatus: http.StatusUnprocessableEntity, Code: "topic_multiple_matches", Description: "Declared topic matched more than one output."}
	case errors.Is(err, sidecar.ErrAdmissionRequestTooLarge):
		refusal = SubmitRefusal{HTTPStatus: http.StatusUnprocessableEntity, Code: "topic_tx_beef_too_large", Description: "Transaction BEEF exceeds the topic filter limit."}
	case errors.Is(err, ErrTopicTxBEEFTooLarge):
		refusal = SubmitRefusal{HTTPStatus: http.StatusUnprocessableEntity, Code: "topic_tx_beef_too_large", Description: "Transaction BEEF exceeds the declared topic limit."}
	case errors.Is(err, ErrNetworkRejected):
		refusal = SubmitRefusal{HTTPStatus: http.StatusUnprocessableEntity, Code: "network_rejected", Description: "The network rejected the transaction."}
	case errors.Is(err, ErrNetworkDoubleSpend):
		refusal = SubmitRefusal{HTTPStatus: http.StatusUnprocessableEntity, Code: "network_double_spend", Description: "The network reported a double-spend attempt."}
	case errors.Is(err, ErrNetworkUnconfirmed):
		refusal = SubmitRefusal{HTTPStatus: http.StatusServiceUnavailable, Code: "network_unconfirmed", Description: "Network acceptance could not be confirmed.", RetryAfter: "5"}
	default:
		return SubmitRefusal{}, false
	}
	refusal.Status = "error"
	refusal.Error = refusal.Description
	return refusal, true
}

// WriteSubmitRefusal writes the identical stable body used by both submit
// routes after DeclaredSubmitRefusal classifies the error.
func WriteSubmitRefusal(w http.ResponseWriter, refusal SubmitRefusal) {
	if refusal.RetryAfter != "" {
		w.Header().Set("Retry-After", refusal.RetryAfter)
	}
	writeJSON(w, refusal.HTTPStatus, refusal)
}

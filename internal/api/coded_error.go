package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/BSVanon/Anvil/internal/messaging"
)

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

type codedError struct {
	Status      string `json:"status"`
	Code        string `json:"code"`
	Description string `json:"description"`
	Error       string `json:"error"`
}

func writeCodedError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, codedError{
		Status: "error", Code: code, Description: description, Error: description,
	})
}

// writeMessagingError reports whether the mapped error is an internal failure
// that the calling handler must log with its server logger.
func writeMessagingError(w http.ResponseWriter, err error) bool {
	status, code, description, internal := messagingErrorParts(err)
	writeCodedError(w, status, code, description)
	return internal
}

// messagingErrorParts maps a messaging error to its HTTP status, canonical
// code and description; internal is true for a failure the handler must log.
func messagingErrorParts(err error) (status int, code, description string, internal bool) {
	switch {
	case errors.Is(err, messaging.ErrInvalidOriginNode):
		return http.StatusInternalServerError, "ERR_INTERNAL", "An internal error has occurred.", true
	case errors.Is(err, messaging.ErrInvalidRecipient):
		return http.StatusBadRequest, "ERR_INVALID_RECIPIENT_KEY", "Recipient must be a valid compressed secp256k1 public key.", false
	case errors.Is(err, messaging.ErrInvalidSender):
		return http.StatusBadRequest, "ERR_INVALID_SENDER", "Sender must be a valid compressed secp256k1 public key.", false
	case errors.Is(err, messaging.ErrInvalidMessageID):
		return http.StatusBadRequest, "ERR_INVALID_MESSAGE_ID", "Invalid message ID.", false
	case errors.Is(err, messaging.ErrDuplicateMessage):
		return http.StatusBadRequest, "ERR_DUPLICATE_MESSAGE", "Duplicate message.", false
	case errors.Is(err, messaging.ErrInvalidMessageBox):
		return http.StatusBadRequest, "ERR_INVALID_MESSAGEBOX", "Invalid message box.", false
	case errors.Is(err, messaging.ErrMessageBoxTooLarge):
		return http.StatusBadRequest, "ERR_MESSAGEBOX_TOO_LARGE", "Message box names must not exceed 128 bytes.", false
	case errors.Is(err, messaging.ErrInvalidMessageBody):
		return http.StatusBadRequest, "ERR_INVALID_MESSAGE_BODY", "Invalid message body.", false
	case errors.Is(err, messaging.ErrMessageBodyTooLarge):
		return http.StatusRequestEntityTooLarge, "ERR_MESSAGE_BODY_TOO_LARGE", "Message bodies must not exceed 1048576 bytes.", false
	case errors.Is(err, messaging.ErrPairQuota):
		return http.StatusTooManyRequests, "ERR_SENDER_QUOTA_EXCEEDED", "Sender quota exceeded for this recipient.", false
	case errors.Is(err, messaging.ErrInboxQuota):
		return http.StatusTooManyRequests, "ERR_INBOX_QUOTA_EXCEEDED", "Recipient inbox quota exceeded.", false
	case errors.Is(err, messaging.ErrStoreFull):
		return http.StatusTooManyRequests, "ERR_NODE_STORE_FULL", "Node message store is full.", false
	}
	return http.StatusInternalServerError, "ERR_INTERNAL", "An internal error has occurred.", true
}

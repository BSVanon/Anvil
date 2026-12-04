package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/messaging"
)

// handleMessageQuote answers GET /permissions/quote in the canonical
// message-box-server shapes (permissions/getQuote.ts): a single recipient gets
// {quote:{deliveryFee,recipientFee}}, several get quotesByRecipient,
// blockedRecipients and totals. Messaging on this node is free and has no
// per-recipient permissions, so every fee is 0, every status is
// "always_allow" and nothing is blocked. The route sits behind BRC-31 like
// /sendMessage, so the reply carries x-bsv-auth-identity-key, which the stock
// client reads as the delivery agent's key.
func (s *Server) handleMessageQuote(w http.ResponseWriter, r *http.Request) {
	if s.msgStore == nil {
		writeError(w, http.StatusServiceUnavailable, "messaging not enabled")
		return
	}
	if _, ok := s.resolveMessageCaller(w, r); !ok {
		return
	}

	query := r.URL.Query()
	recipients := query["recipient"]
	box := query.Get("messageBox")
	if len(recipients) == 0 || !query.Has("messageBox") {
		writeCodedError(w, http.StatusBadRequest, "ERR_MISSING_PARAMETERS", "recipient and messageBox parameters are required.")
		return
	}
	if strings.TrimSpace(box) == "" || len(box) > messaging.MaxMessageBoxBytes {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_MESSAGE_BOX",
			fmt.Sprintf("messageBox must be a non-empty string of at most %d bytes.", messaging.MaxMessageBoxBytes))
		return
	}
	if len(recipients) > maxSendRecipients {
		writeCodedError(w, http.StatusBadRequest, "ERR_TOO_MANY_RECIPIENTS",
			fmt.Sprintf("A quote may include at most %d recipients.", maxSendRecipients))
		return
	}
	var invalid []string
	for i, recipient := range recipients {
		if messaging.ValidateRecipientKey(recipient) != nil {
			invalid = append(invalid, fmt.Sprint(i))
		}
	}
	if len(invalid) > 0 {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_PUBLIC_KEY",
			fmt.Sprintf("Invalid recipient public key at index(es): %s.", strings.Join(invalid, ", ")))
		return
	}

	if len(recipients) == 1 {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":      "success",
			"description": "Message delivery quote generated.",
			"quote":       map[string]any{"deliveryFee": 0, "recipientFee": 0},
		})
		return
	}
	quotes := make([]map[string]any, 0, len(recipients))
	for _, recipient := range recipients {
		quotes = append(quotes, map[string]any{
			"recipient": recipient, "messageBox": box,
			"deliveryFee": 0, "recipientFee": 0, "status": "always_allow",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":            "success",
		"description":       fmt.Sprintf("Message delivery quotes generated for %d recipients.", len(recipients)),
		"quotesByRecipient": quotes,
		"blockedRecipients": []string{},
		"totals":            map[string]any{"deliveryFees": 0, "recipientFees": 0, "totalForPayableRecipients": 0},
	})
}

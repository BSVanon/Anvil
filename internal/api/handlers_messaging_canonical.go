package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// maxSendRecipients is the most recipients one /sendMessage may name. It
// matches the canonical message-box-server default.
const maxSendRecipients = 100

// sendResult is one delivered copy in the canonical success response.
type sendResult struct {
	Recipient string `json:"recipient"`
	MessageID string `json:"messageId"`
}

// messageCopyRate and messageCopyBurst bound the copies one client address may
// have stored and forwarded: one token per copy, 30 a second with a burst of
// 100. A receiving peer admits 30 forwards a second per sending peer with the
// same burst, so one full batch passes and one address cannot push more
// forwards than a receiver takes.
const (
	messageCopyRate  = 30
	messageCopyBurst = 100
)

// canonicalSend is the nested /sendMessage body of the canonical
// message-box-server and its stock client:
//
//	{"message": {"recipient"|"recipients": ..., "messageBox": ..., "messageId": ..., "body": ...}, "payment": ...}
//
// Validation follows message-box-server's sendMessage.ts, in its order, and
// finishes before anything is stored. A batch is all or none: the quota and
// slot checks cover every copy, the stored copies reach disk in one write,
// and the forwards go out only after that commit. Each recipient's copy takes
// the home-aware plan a flat send takes (planSend).
//
// payment is accepted and ignored: messaging here is free, which is what the
// canonical server does when every fee is 0. It is never read, internalized or
// broadcast.
//
// Divergences kept from the canonical server, all documented in
// docs/API_REFERENCE.md: a message ID must be printable ASCII (the rule a
// forwarded copy meets); an ID the recipient already acknowledged is accepted
// again as a fresh message; an identical resend that is still held counts as
// delivered where the canonical server answers a duplicate; a resend with
// another body replaces a copy this node keeps only as a relay (the recipient
// may have acknowledged it at its home), where the canonical server, which is
// always the home, answers a duplicate while it holds the message; the same
// recipient twice is refused; and two messages with one ID can share an
// inbox when their senders or origin nodes differ.
func (s *Server) canonicalSend(w http.ResponseWriter, r *http.Request, caller messageCaller, rawMessage json.RawMessage) {
	var msg struct {
		Recipient  json.RawMessage `json:"recipient"`
		Recipients json.RawMessage `json:"recipients"`
		MessageBox json.RawMessage `json:"messageBox"`
		MessageID  json.RawMessage `json:"messageId"`
		Body       json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(rawMessage, &msg); err != nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_MESSAGE_REQUIRED", "Please provide a valid message to send!")
		return
	}

	var box string
	if json.Unmarshal(msg.MessageBox, &box) != nil || strings.TrimSpace(box) == "" {
		writeMessagingError(w, messaging.ErrInvalidMessageBox)
		return
	}
	box = strings.TrimSpace(box)
	if err := messaging.ValidateBox(box); err != nil {
		writeMessagingError(w, err)
		return
	}
	var body string
	if json.Unmarshal(msg.Body, &body) != nil || strings.TrimSpace(body) == "" {
		writeMessagingError(w, messaging.ErrInvalidMessageBody)
		return
	}
	if err := messaging.ValidateSendContent(box, body); err != nil {
		writeMessagingError(w, err)
		return
	}

	recipients, code, desc := parseSendRecipients(msg.Recipients, msg.Recipient)
	if code != "" {
		writeCodedError(w, http.StatusBadRequest, code, desc)
		return
	}
	seen := make(map[string]struct{}, len(recipients))
	for _, recipient := range recipients {
		if messaging.ValidateRecipientKey(recipient) != nil {
			writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_RECIPIENT_KEY", "Invalid recipient key: "+recipient)
			return
		}
		// The same recipient twice would put two copies in one inbox slot.
		key := strings.ToLower(recipient)
		if _, dup := seen[key]; dup {
			writeMessagingError(w, messaging.ErrDuplicateMessage)
			return
		}
		seen[key] = struct{}{}
	}
	ids, code, desc := parseSendMessageIDs(msg.MessageID, len(recipients))
	if code != "" {
		writeCodedError(w, http.StatusBadRequest, code, desc)
		return
	}
	for _, id := range ids {
		if err := messaging.ValidateClientMessageID(id); err != nil {
			writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_MESSAGEID", "Each messageId must be 1 to 256 printable ASCII characters.")
			return
		}
	}

	// Each copy is charged: a batch is limited by its work, not only by the
	// request that carries it.
	if !s.chargeCopies(w, r, len(recipients)) {
		return
	}

	plans := make([]sendPlan, len(recipients))
	copies := make([]messaging.BatchCopy, len(recipients))
	for i, recipient := range recipients {
		plans[i] = s.planSend(strings.ToLower(recipient))
		// A copy kept nowhere here must have a peer to go to.
		if !plans[i].store && !s.hasForwardTarget(recipient) {
			writeCodedError(w, http.StatusServiceUnavailable, "ERR_MESSAGE_UNDELIVERED",
				"The message could not be stored or forwarded to any peer.")
			return
		}
		copies[i] = messaging.BatchCopy{
			Message: messaging.Message{
				Sender: caller.identityHex, Recipient: recipient,
				MessageBox: box, Body: body, MessageID: ids[i],
			},
			Store: plans[i].store,
			Relay: plans[i].relay,
		}
		if plans[i].elsewhere {
			copies[i].TTLSeconds = plans[i].ttl
		}
	}

	if _, err := s.msgStore.CommitBatch(copies, s.identityPub); err != nil {
		if writeMessagingError(w, err) {
			s.logger.Error("messagebox batch send failed", "error_class", netguard.ErrorClass(err))
		}
		return
	}

	// The batch is stored. The one error left is a relay-only copy that found
	// no peer after the earlier check; nothing of it is kept here, and sending
	// the same batch again finishes it (the stored copies read as delivered).
	undelivered := false
	results := make([]sendResult, 0, len(recipients))
	for i, recipient := range recipients {
		if plans[i].forward && s.forwarder() != nil {
			if sentTo := s.forwarder().ForwardMessage(&copies[i].Message); sentTo == 0 && !plans[i].store {
				undelivered = true
			}
		}
		results = append(results, sendResult{Recipient: recipient, MessageID: ids[i]})
	}
	if undelivered {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_MESSAGE_UNDELIVERED",
			"The message could not be stored or forwarded to any peer.")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "success",
		"message": fmt.Sprintf("Your message has been sent to %d recipient(s).", len(results)),
		"results": results,
	})
}

// chargeCopies takes n tokens from the per-address copy bucket and, when it
// is empty, answers 429 and reports false. Both send forms pay it: a nested
// batch one token per recipient, a flat send one token.
func (s *Server) chargeCopies(w http.ResponseWriter, r *http.Request, n int) bool {
	if s.messageCopyLimiter == nil ||
		s.messageCopyLimiter.allowRequestN(r, n) {
		return true
	}
	w.Header().Set("Retry-After", "1")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(messageboxRateLimitBody))
	return false
}

// hasForwardTarget reports whether a forward of a message for recipient has a
// peer to go to.
func (s *Server) hasForwardTarget(recipient string) bool {
	f := s.forwarder()
	return f != nil && f.ForwardTargetCount(recipient) > 0
}

// messageForwarder is what a batch send needs of the mesh.
type messageForwarder interface {
	ForwardMessage(*messaging.Message) int
	ForwardTargetCount(recipient string) int
}

// forwarder returns the mesh forwarder, or nil when there is none. A test sets
// forwardOverride to stand in for the gossip manager.
func (s *Server) forwarder() messageForwarder {
	if s.forwardOverride != nil {
		return s.forwardOverride
	}
	if s.gossipMgr != nil {
		return s.gossipMgr
	}
	return nil
}

// parseSendRecipients reads "recipients ?? recipient" as a string or an
// array of strings, trimmed, at least one and at most maxSendRecipients.
func parseSendRecipients(recipients, recipient json.RawMessage) ([]string, string, string) {
	raw := recipients
	if isJSONNull(raw) {
		raw = recipient
	}
	if isJSONNull(raw) {
		return nil, "ERR_RECIPIENT_REQUIRED", `Missing recipient(s). Provide "recipient" or "recipients".`
	}
	list, ok := stringOrStringList(raw)
	if !ok {
		// A non-string element can never be a valid key.
		return nil, "ERR_INVALID_RECIPIENT_KEY", "Recipients must be strings."
	}
	if len(list) == 0 || len(list) > maxSendRecipients {
		return nil, "ERR_TOO_MANY_RECIPIENTS",
			fmt.Sprintf("A message must name between 1 and %d recipients.", maxSendRecipients)
	}
	for i := range list {
		list[i] = strings.TrimSpace(list[i])
	}
	return list, "", ""
}

// parseSendMessageIDs reads messageId as a string or an array, one per
// recipient in the same order.
func parseSendMessageIDs(raw json.RawMessage, recipientCount int) ([]string, string, string) {
	if isJSONNull(raw) {
		return nil, "ERR_MESSAGEID_REQUIRED", "Missing messageId."
	}
	ids, ok := stringOrStringList(raw)
	count := len(ids)
	if !ok {
		var anyList []json.RawMessage
		if json.Unmarshal(raw, &anyList) == nil {
			count = len(anyList)
		} else {
			count = 1
		}
	}
	if recipientCount > 1 && count == 1 {
		return nil, "ERR_MESSAGEID_COUNT_MISMATCH",
			fmt.Sprintf("Provided 1 messageId for %d recipients. Provide one messageId per recipient (same order).", recipientCount)
	}
	if count != recipientCount {
		return nil, "ERR_MESSAGEID_COUNT_MISMATCH",
			fmt.Sprintf("Recipients (%d) and messageId count (%d) must match.", recipientCount, count)
	}
	if !ok {
		return nil, "ERR_INVALID_MESSAGEID", "Each messageId must be a non-empty string."
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || len(id) > messaging.MaxMessageIDBytes {
			return nil, "ERR_INVALID_MESSAGEID", "Each messageId must be a non-empty string."
		}
	}
	return ids, "", ""
}

func isJSONNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

// stringOrStringList decodes a JSON string as a one-element list, or a JSON
// array of strings. ok is false for anything else.
func stringOrStringList(raw json.RawMessage) ([]string, bool) {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}, true
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return list, true
	}
	return nil, false
}

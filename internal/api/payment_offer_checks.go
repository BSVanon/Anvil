package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/spv"
)

// checkBroadcastStructure is the pre-offer structure check; a variable so a
// test can observe what the request holds while the BEEF is parsed.
var checkBroadcastStructure = spv.CheckStructure

// refuseBeforeBRC105Offer runs the row's deterministic checks before a
// multipart-capable offer is issued, so a payer is never asked to pay for a
// request the route always refuses (rule 1). It answers r, with the route's
// own refusal, when it refuses. The paid handler keeps its own checks.
func (pg *PaymentGate) refuseBeforeBRC105Offer(w http.ResponseWriter, r *http.Request, row paymentBindingRow) bool {
	if row.offerCheck == nil || pg.offerChecks == nil {
		return false
	}
	return row.offerCheck(pg.offerChecks, w, r, boundedRequestBody(r))
}

// boundedRequestBody reads r's body, which BRC-31 has already bounded and
// buffered, from memory, and leaves r.Body readable again.
func boundedRequestBody(r *http.Request) []byte {
	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	return body
}

// refuseOverBRC105Payload refuses, with 413, a paid request on a row whose
// handler reads at most payloadLimit body bytes when its service payload (the
// body the handler sees: for a form, the unwrapped part) is longer. The
// handler would act on a truncated prefix while the payment's recovery
// record binds the whole body, so no payment is taken for it.
func refuseOverBRC105Payload(w http.ResponseWriter, r *http.Request) bool {
	row, ok := brc105MultipartRow(r)
	if !ok || row.payloadLimit <= 0 || int64(len(boundedRequestBody(r))) <= row.payloadLimit {
		return false
	}
	writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
	return true
}

// refuseUnservableBroadcast refuses what handleBroadcast always refuses for
// these bytes alone: a body readBEEF cannot decode, one that decodes to no
// transaction bytes (the SDK default `{}` body), or a BEEF the validator
// refuses before any proof is checked (unparsable, too complex for beefscan,
// refused, not a relay format), with the handler's own answers.
//
// A body longer than readBEEF takes (maxBroadcastBody) is refused first, with
// 413: the handler would read only its prefix. The parse then holds the
// guard's parse headroom for the BEEF bytes readBEEF returns, on top of the
// eight bytes per body byte the BRC-31 read reserved, and returns it after.
func refuseUnservableBroadcast(s *Server, w http.ResponseWriter, r *http.Request, body []byte) bool {
	if len(body) > maxBroadcastBody {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return true
	}
	beef, err := readBEEF(&http.Request{Header: r.Header, Body: io.NopCloser(bytes.NewReader(body))})
	if err != nil || len(beef) == 0 {
		writeError(w, http.StatusBadRequest, "invalid BEEF request")
		return true
	}
	if ticket, signed := routeguard.ResponseTicket(r.Context()); signed {
		held, err := ticket.ReserveParse(r.Context(), int64(len(beef)))
		if errors.Is(err, routeguard.ErrOverPool) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return true
		}
		if err != nil {
			s.writeBRC31BodyError(w, err) // 503 with Retry-After when busy
			return true
		}
		defer ticket.Unreserve(held)
	}
	if refusal := checkBroadcastStructure(beef); refusal != nil {
		writeBroadcastInvalid(w, r, refusal)
		return true
	}
	return false
}

// refuseUnservableEnvelope refuses what handlePostData always refuses for
// these bytes and the node's configuration: no envelope store (503), a body
// that is not an envelope (400), an envelope that fails validation, or one
// over the store's durable size or ephemeral TTL (422), with the handler's
// own answers.
func refuseUnservableEnvelope(s *Server, w http.ResponseWriter, _ *http.Request, body []byte) bool {
	if s.envelopeStore == nil {
		writeError(w, http.StatusServiceUnavailable, "envelope store not configured")
		return true
	}
	env, err := envelope.UnmarshalEnvelope(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid envelope JSON")
		return true
	}
	if env.Validate() != nil || s.envelopeStore.CheckLimits(env) != nil {
		writeError(w, http.StatusUnprocessableEntity, "envelope rejected")
		return true
	}
	return false
}

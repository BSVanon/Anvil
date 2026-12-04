package api

import (
	"errors"
	"net/http"

	"github.com/BSVanon/Anvil/internal/relay"
)

// writeRelayError writes a fixed coded error. No text names the destination,
// the address it resolved to or the cause of the failure.
func writeRelayError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, relay.ErrDestination):
		writeCodedError(w, http.StatusBadRequest, "ERR_RELAY_DESTINATION_REFUSED", "The relay destination is not allowed.")
	case errors.Is(err, relay.ErrHeaderRefused):
		writeCodedError(w, http.StatusBadRequest, "ERR_RELAY_HEADER_REFUSED", "The relay does not pass one of the named headers.")
	case errors.Is(err, relay.ErrBadRequest):
		writeCodedError(w, http.StatusBadRequest, "ERR_RELAY_BAD_REQUEST", "The relay request has an invalid content type or repeated header names.")
	case errors.Is(err, relay.ErrBodyTooLarge):
		writeCodedError(w, http.StatusRequestEntityTooLarge, "ERR_RELAY_BODY_TOO_LARGE", "The relay body is over this node's limit.")
	case errors.Is(err, relay.ErrRedirect):
		writeCodedError(w, http.StatusBadGateway, "ERR_RELAY_REDIRECT", "The destination answered with a redirect, which the relay does not follow.")
	case errors.Is(err, relay.ErrResponseTooLarge):
		writeCodedError(w, http.StatusBadGateway, "ERR_RELAY_RESPONSE_TOO_LARGE", "The destination's answer is over the relay's limit.")
	default:
		writeCodedError(w, http.StatusBadGateway, "ERR_RELAY_UNREACHABLE", "The destination could not be reached.")
	}
}

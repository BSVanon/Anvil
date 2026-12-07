package api

import (
	"errors"
	"net/http"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
)

// ohttpBodyExpansion is the heap one byte of an outer OHTTP body may cost: the
// body as read, its decrypted plaintext and the decoded inner request.
const ohttpBodyExpansion int64 = 4

// readOHTTPOuterBody admits and reads the outer request body under the same
// process-wide memory, read-count, arrival deadline and per-client share as
// the other public body routes (routeguard), so many addresses cannot each
// hold a body of the full cap at once. The ticket's reservation covers the
// body until the caller closes it; the caller closes it when ok is true. When
// ok is false the refusal has been written.
func (s *Server) readOHTTPOuterBody(w http.ResponseWriter, outer *http.Request, limit int) (ticket *routeguard.Ticket, raw []byte, ok bool) {
	ticket, err := routeguard.Or(s.brc31BodyGuard).Begin(w, outer, false)
	if err != nil {
		routeguard.Refuse(w, outer)
		writeOHTTPReadError(w, err)
		return nil, nil, false
	}
	route := routeguard.Route{MaxBody: int64(limit), Expansion: ohttpBodyExpansion, ReadTimeout: routeguard.BEEFReadTimeout}
	raw, err = ticket.ReadBody(w, outer, route)
	if err != nil {
		ticket.Close()
		writeOHTTPReadError(w, err)
		return nil, nil, false
	}
	return ticket, raw, true
}

func writeOHTTPReadError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		ohttpRefusedTooLarge.Inc()
		writeCodedError(w, http.StatusRequestEntityTooLarge, "ERR_OHTTP_REQUEST_TOO_LARGE", "The encapsulated request is too large.")
	case errors.Is(err, routeguard.ErrBusy):
		ohttpRefusedBusy.Inc()
		routeguard.SetRetryAfter(w)
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_OHTTP_BUSY", "The OHTTP gateway is busy. Please retry later.")
	case errors.Is(err, routeguard.ErrReadTimeout):
		writeCodedError(w, http.StatusRequestTimeout, "ERR_OHTTP_REQUEST_TIMEOUT", "The encapsulated request did not arrive in time.")
	default:
		writeCodedError(w, http.StatusBadRequest, "ERR_OHTTP_INVALID_REQUEST", "The encapsulated request could not be read.")
	}
}

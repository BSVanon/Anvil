package sidecar

import (
	"net/http"
	"strconv"
)

// writeBuffered commits a buffered upstream answer. A 205 Reset Content must
// carry no content (RFC 9110, 15.3.6), so a body the side-car sends with one
// is dropped and the answer goes out with Content-Length 0. A 204 and a 304
// carry none either: net/http drops their body and no length is set.
func writeBuffered(w http.ResponseWriter, status int, response []byte) {
	switch status {
	case http.StatusNoContent, http.StatusNotModified:
	case http.StatusResetContent:
		w.Header().Set("Content-Length", "0")
		response = nil
	default:
		w.Header().Set("Content-Length", strconv.Itoa(len(response)))
	}
	w.WriteHeader(status)
	_, _ = w.Write(response)
}

// releaseOnCancel frees the entry's concurrency slot as soon as a forward
// ends because its client went away. The handler may still be settling or
// unwinding for a while, and a gone client must not hold the slot through it.
// A forward that ends any other way keeps the slot until the caller's Release.
func (res *Reservation) releaseOnCancel(req *http.Request) {
	if req.Context().Err() != nil {
		res.Release()
	}
}

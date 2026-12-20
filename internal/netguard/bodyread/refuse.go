package bodyread

import (
	"bytes"
	"io"
	"net/http"
	"time"
)

// Refuse gives up an unread request body and closes the connection after the response.
func Refuse(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength == 0 {
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Unix(1, 0))
	CloseAfter(w)
}

// CloseAfter tells the server to close the connection after its answer.
func CloseAfter(w http.ResponseWriter) {
	_, _ = http.MaxBytesReader(w, io.NopCloser(bytes.NewReader([]byte{0})), 0).Read(make([]byte, 1))
}

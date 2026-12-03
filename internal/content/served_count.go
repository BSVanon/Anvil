package content

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/counters"
)

// writeCounted writes a content body and counts the bytes actually served.
// A HEAD request is not served a body (the Go server discards it though
// Write still reports the length), so it counts nothing.
func writeCounted(w http.ResponseWriter, r *http.Request, data []byte) {
	n, _ := w.Write(data)
	if r.Method == http.MethodHead {
		return
	}
	counters.ContentBytes.Add(uint64(n))
}

package sidecar

import (
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
)

const (
	maxScopedReadsPerEntry = 2
	maxScopedInFlightBytes = 64 << 20
)

func rejectScopedBody(w *scopedResponse, r *http.Request, status int, code string) {
	if r.Body != nil && r.Body != http.NoBody {
		// Skip the pre-response drain, and expire reads before net/http's
		// final body close so it cannot wait for a rejected upload.
		w.Header().Set("Connection", "close")
		routeguard.Refuse(w.Unwrap(), r)
	}
	controlError(w, status, code)
}

func (c *Control) scopedBody(w *scopedResponse, r *http.Request, name string, limit int64) ([]byte, func(), bool) {
	declared := r.ContentLength
	if declared > limit {
		rejectScopedBody(w, r, http.StatusRequestEntityTooLarge, "ERR_SIDECAR_BODY_TOO_LARGE")
		return nil, nil, false
	}
	if r.Body == nil || r.Body == http.NoBody {
		return nil, func() {}, true
	}

	size := declared
	if declared <= 0 {
		size = min(limit, maxControlBody)
	}
	if !c.reserveScopedBody(name, size) {
		rejectScopedBody(w, r, http.StatusTooManyRequests, "ERR_SIDECAR_BODY_BUSY")
		return nil, nil, false
	}
	// Keep the bytes reserved through dispatch, while the handler's request
	// body still references the buffer. Release the read slot after buffering.
	release := func() {
		c.mu.Lock()
		c.scopedBytes -= size
		c.mu.Unlock()
	}
	keep := false
	defer func() {
		c.mu.Lock()
		c.scopedReads[name]--
		if c.scopedReads[name] == 0 {
			delete(c.scopedReads, name)
		}
		c.mu.Unlock()
		if !keep {
			release()
		}
	}()

	body := make([]byte, size)
	n, err := io.ReadFull(r.Body, body)
	if err == nil {
		var extra [1]byte
		if _, err = io.ReadFull(r.Body, extra[:]); err == nil {
			rejectScopedBody(w, r, http.StatusRequestEntityTooLarge, "ERR_SIDECAR_BODY_TOO_LARGE")
			return nil, nil, false
		}
	} else if declared <= 0 && err == io.ErrUnexpectedEOF {
		err = io.EOF
	}
	if err != io.EOF || (declared > 0 && int64(n) != declared) {
		rejectScopedBody(w, r, http.StatusUnauthorized, "ERR_SIDECAR_AUTH")
		return nil, nil, false
	}
	_ = r.Body.Close()
	keep = true
	return body[:n], release, true
}

func (c *Control) reserveScopedBody(name string, size int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scopedReads[name] >= maxScopedReadsPerEntry || c.scopedBytes+size > maxScopedInFlightBytes {
		return false
	}
	if c.scopedReads == nil {
		c.scopedReads = make(map[string]int)
	}
	c.scopedReads[name]++
	c.scopedBytes += size
	return true
}

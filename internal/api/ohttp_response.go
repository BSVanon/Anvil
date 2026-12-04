package api

import (
	"bytes"
	"errors"
	"net/http"
	"sync"
)

var errOHTTPResponseLimit = errors.New("ohttp response limit reached")

// ohttpResponseWriter buffers one inner response. It implements Flusher so a
// handler that attempts streaming can be identified and refused.
type ohttpResponseWriter struct {
	mu       sync.Mutex
	header   http.Header
	body     bytes.Buffer
	status   int
	limit    int
	tooLarge bool
	flushed  bool
	stopped  bool
}

func newOHTTPResponseWriter(limit int) *ohttpResponseWriter {
	return &ohttpResponseWriter{header: make(http.Header), limit: limit}
}

func (w *ohttpResponseWriter) Header() http.Header { return w.header }

func (w *ohttpResponseWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 && !w.stopped {
		w.status = status
	}
}

func (w *ohttpResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return 0, http.ErrHandlerTimeout
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if len(p) > w.limit-w.body.Len() {
		w.tooLarge = true
		return 0, errOHTTPResponseLimit
	}
	return w.body.Write(p)
}

func (w *ohttpResponseWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.flushed = true
}

type ohttpRecordedResponse struct {
	header   http.Header
	body     []byte
	status   int
	tooLarge bool
	flushed  bool
}

func (w *ohttpResponseWriter) stop() ohttpRecordedResponse {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	return ohttpRecordedResponse{
		header: w.header.Clone(), body: append([]byte(nil), w.body.Bytes()...), status: status,
		tooLarge: w.tooLarge, flushed: w.flushed,
	}
}

func (w *ohttpResponseWriter) abandon() {
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
}

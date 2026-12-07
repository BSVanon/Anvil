package api

import (
	"bytes"
	"context"
	"net/http"
	"strings"
)

type brc31AuthStateKey struct{}

// brc31AuthState records, per request, what the application handler itself
// wrote, so a 5xx the authentication middleware writes can be told apart from
// one the application wrote. The middleware holds the application's response
// back and only copies it to the real writer after it has signed it, so a 5xx
// that reaches the real writer is either the application's (copied through) or
// the middleware's own, before the handler ran or after it, when signing the
// response failed.
type brc31AuthState struct {
	appStatus int
	appBody   bytes.Buffer
}

// brc31FixedAuthFailure wraps an authentication middleware so that a 5xx the
// middleware itself writes is never forwarded: the middleware answers any auth
// error it does not recognise with a 500 that carries the raw error text,
// including for an unauthenticated caller. A 5xx whose text names the
// certificate revocation watch answers the coded 503, and every other one
// answers the fixed 401. A 5xx the application handler wrote is passed through
// unchanged.
func brc31FixedAuthFailure(factory brc31AuthFactory, inner http.Handler) http.Handler {
	guarded := factory.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if state, ok := r.Context().Value(brc31AuthStateKey{}).(*brc31AuthState); ok {
			w = &brc31AppWriter{ResponseWriter: w, state: state}
		}
		inner.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state := &brc31AuthState{}
		request := r.WithContext(context.WithValue(r.Context(), brc31AuthStateKey{}, state))
		out := &brc31AuthFailureWriter{ResponseWriter: w, request: request, state: state}
		guarded.ServeHTTP(out, request)
		out.finish()
	})
}

// brc31AppWriter is the writer the application handler sees. It remembers a
// 5xx status and its body, which is small, to recognise that response later.
type brc31AppWriter struct {
	http.ResponseWriter
	state *brc31AuthState
}

func (w *brc31AppWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush keeps a streaming handler (server-sent events on an unauthenticated
// request) working: it reaches the real writer when that writer can flush.
func (w *brc31AppWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *brc31AppWriter) WriteHeader(status int) {
	if w.state.appStatus == 0 {
		w.state.appStatus = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *brc31AppWriter) Write(b []byte) (int, error) {
	if w.state.appStatus == 0 {
		w.state.appStatus = http.StatusOK
	}
	if w.state.appStatus >= 500 {
		w.state.appBody.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

// brc31AuthFailureWriter passes everything below 500 straight through and
// holds a 5xx until the middleware returns, so one decision covers the status
// and the body.
type brc31AuthFailureWriter struct {
	http.ResponseWriter
	request   *http.Request
	state     *brc31AuthState
	wroteHead bool
	held      bool
	status    int
	body      bytes.Buffer
}

func (w *brc31AuthFailureWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *brc31AuthFailureWriter) Flush() {
	if w.held {
		return
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *brc31AuthFailureWriter) WriteHeader(status int) {
	if w.wroteHead {
		return
	}
	w.wroteHead = true
	if status >= 500 {
		w.held, w.status = true, status
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *brc31AuthFailureWriter) Write(b []byte) (int, error) {
	if !w.wroteHead {
		w.WriteHeader(http.StatusOK)
	}
	if w.held {
		return w.body.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

// finish answers a held 5xx once the middleware has returned.
func (w *brc31AuthFailureWriter) finish() {
	if !w.held {
		return
	}
	if w.state.appStatus == w.status && bytes.Equal(w.state.appBody.Bytes(), w.body.Bytes()) {
		w.ResponseWriter.WriteHeader(w.status)
		_, _ = w.ResponseWriter.Write(w.body.Bytes())
		return
	}
	header := w.ResponseWriter.Header()
	for name := range header {
		if strings.HasPrefix(strings.ToLower(name), "x-bsv-auth") {
			delete(header, name)
		}
	}
	header.Del("Content-Length")
	if bytes.Contains(w.body.Bytes(), certificateWatchUnavailableMarker) {
		writeCodedError(w.ResponseWriter, http.StatusServiceUnavailable, "ERR_CERTIFICATE_WATCH_UNAVAILABLE", "The certificate revocation watch is unavailable.")
		return
	}
	writeBRC31AuthenticationFailed(w.ResponseWriter, w.request)
}

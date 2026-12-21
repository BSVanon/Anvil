package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

type paidResultKey struct{}

type paidResultRequest struct {
	store               *paidResultStore
	method              paymentMethod
	binding             paidResultBinding
	rawQueryDigest      [sha256.Size]byte
	window              time.Duration
	reservation         *storage.Reservation
	uploadStore         *storage.Store
	reservationDeadline time.Time
	allowReplay         func() bool
	releaseInFlight     func()
}

type paidResultBinding struct {
	Method            string
	Path              string
	Body              [32]byte
	Identity          [32]byte
	ContentTypeDigest *[sha256.Size]byte `json:",omitempty"`
}

type paidResult struct {
	TxID            string
	Binding         paidResultBinding
	Window          time.Duration
	Expires         time.Time
	Status          int
	Header          http.Header
	Body            []byte
	Reservation     *storage.Reservation `json:",omitempty"`
	RetiredUploadID string               `json:",omitempty"`
}

// Replay delivers the original service result (BRC-105 §6.4) without
// admitting a second request (BRC-105 §8.1). BRC-166 §5.6 describes the
// same dropped-response principle for P2PKH-402.
func (s *paidResultStore) beginPaidResult(r *http.Request, window time.Duration) *http.Request {
	if s == nil || window <= 0 {
		return r
	}
	method := paidResultMethod(r)
	if method == paymentMethodNone {
		return r
	}
	binding := paidResultBinding{Method: r.Method, Path: r.URL.Path}
	var rawQueryDigest [sha256.Size]byte
	if method == paymentMethodBRC105 {
		digest := sha256.Sum256([]byte(brc105AuthenticatedContentType(r.Header.Get("Content-Type"))))
		binding.ContentTypeDigest = &digest
		rawQueryDigest = sha256.Sum256([]byte(r.URL.RawQuery))
	}
	if identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context()); err == nil && identity != nil {
		binding.Identity = sha256.Sum256(identity.Compressed())
	}
	if r.Body != nil && r.Body != http.NoBody {
		// BRC-31 has already bounded the body on the wire. Read a bounded
		// copy and restore the stream for the route's usual JSON checks.
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBRC31DefaultBody+1))
		r.Body = paidResultBody{Reader: io.MultiReader(bytes.NewReader(body), r.Body), Closer: r.Body}
		if err != nil || int64(len(body)) > maxBRC31DefaultBody {
			return r
		}
		binding.Body = sha256.Sum256(body)
	} else {
		binding.Body = sha256.Sum256(nil)
	}
	req := &paidResultRequest{store: s, method: method, binding: binding, rawQueryDigest: rawQueryDigest, window: window}
	return r.WithContext(context.WithValue(r.Context(), paidResultKey{}, req))
}

// Check admission and the blocklist on a match, including payments in flight.
// A miss leaves fresh request validation and settlement to the route.
func replayPaidResult(w http.ResponseWriter, r *http.Request, allow func() bool) bool {
	req, ok := r.Context().Value(paidResultKey{}).(*paidResultRequest)
	if !ok {
		return false
	}
	req.allowReplay = allow
	return req.replay(w, r, true)
}

func (req *paidResultRequest) replay(w http.ResponseWriter, r *http.Request, refuseTypeMismatch bool) bool {
	key, txid := paidResultCredential(r, req.method)
	if key == "" {
		return false
	}
	result, found, inFlight := req.store.findOrInFlight(key, txid, req.binding, req.rawQueryDigest)
	if !found && !inFlight {
		if refuseTypeMismatch && result.TxID != "" {
			writeMalformedBRC105(w, http.StatusBadRequest)
			return true
		}
		return false
	}
	if req.allowReplay != nil && !req.allowReplay() {
		return true
	}
	if inFlight {
		setRetryAfter(w, directPaymentBusyRetry)
		writeBRC105InFlight(w)
		return true
	}
	for name, values := range result.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(result.Status)
	_, _ = w.Write(result.Body)
	return true
}

type paidResultBody struct {
	io.Reader
	io.Closer
}

func (pg *PaymentGate) servePaidResult(w http.ResponseWriter, r *http.Request, next http.HandlerFunc, receipt *X402Receipt, method paymentMethod) {
	r = r.WithContext(pg.withPayment(r.Context(), receipt))
	req, ok := r.Context().Value(paidResultKey{}).(*paidResultRequest)
	if !ok {
		next(w, r)
		return
	}
	key, txid := paidResultCredential(r, method)
	if key == "" || txid != receipt.TxID {
		next(w, r)
		return
	}
	initial := w.Header().Clone()
	buffer := &paidResultWriter{ResponseWriter: w}
	next(buffer, r)
	if !buffer.sent && buffer.status >= 200 && buffer.status < 300 {
		if req.reservation != nil && !req.uploadStore.TrackPaidUpload(req.reservation.ID) {
			req.finishInFlight()
			buffer.send()
			return
		}
		header := make(http.Header)
		for name, values := range w.Header() {
			if name == HeaderX402Receipt || name == http.CanonicalHeaderKey(headerBRC105Paid) || !slices.Equal(initial[name], values) {
				header[name] = values
			}
		}
		// A crash after the handler succeeds but before the durable result
		// write leaves the payment consumed. The usual replay refusal applies
		// and the node keeps the fee.
		deadline := time.Now().Add(req.window)
		if req.reservation != nil {
			deadline = req.reservationDeadline
		}
		req.store.save(key, paidResult{
			TxID: txid, Binding: req.binding, Window: req.window, Expires: deadline,
			Status: buffer.status, Header: header, Body: buffer.body.Bytes(), Reservation: req.reservation,
		}, deadline)
	}
	req.finishInFlight()
	buffer.send()
}

// The opted-in routes return small, unstreamed results. Larger responses
// pass through once they cross the per-record bound.
type paidResultWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
	sent   bool
}

func (w *paidResultWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	if status < 200 || status >= 300 {
		w.send()
	}
}

func (w *paidResultWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if !w.sent && len(body) > paidResultMaxRecordBytes-w.body.Len() {
		w.send()
	}
	if w.sent {
		return w.ResponseWriter.Write(body)
	}
	return w.body.Write(body)
}

func (w *paidResultWriter) send() {
	if w.sent || w.status == 0 {
		return
	}
	w.sent = true
	w.ResponseWriter.WriteHeader(w.status)
	if w.body.Len() != 0 {
		_, _ = w.ResponseWriter.Write(w.body.Bytes())
	}
}

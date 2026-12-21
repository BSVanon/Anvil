package sidecar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

var requestHeaders = []string{
	"Content-Type", "Accept", "Accept-Language", "If-None-Match", "If-Modified-Since", "User-Agent",
}

var responseHeaders = []string{
	"Content-Type", "Cache-Control", "ETag", "Last-Modified", "Content-Language", "Content-Disposition",
}

type Failure struct {
	Status      int
	Code        string
	Description string
}

func Unavailable(status int) *Failure {
	return &Failure{status, "ERR_SIDECAR_UNAVAILABLE", "Sidecar unavailable."}
}

// BadPath is the refusal of a request target Forward does not accept.
func BadPath() *Failure {
	return &Failure{http.StatusBadRequest, "ERR_SIDECAR_BAD_PATH", "Invalid sidecar request target."}
}

// ValidTarget reports whether Forward accepts u's path below the side-car
// name, so a caller can refuse a bad target before it charges for it.
func ValidTarget(u *url.URL) bool {
	_, rest := SplitPath(u)
	return safePath(rest)
}

// SplitPath matches the sidecar prefix and splits its escaped path at the
// first slash after the name. Escapes in the remaining path are preserved.
func SplitPath(u *url.URL) (name, rest string) {
	path, ok := strings.CutPrefix(u.EscapedPath(), "/svc/")
	if !ok {
		return "", ""
	}
	name, rest, found := strings.Cut(path, "/")
	if found {
		rest = "/" + rest
	}
	return name, rest
}

// Forward writes a buffered upstream response on success. On failure it
// returns the public error before committing any upstream headers or bytes.
// An upstream 402 is translated to 502.
// Quote is the one call that reads its price.
func (r *Registry) Forward(w http.ResponseWriter, req *http.Request, entry Entry, caller Caller) *Failure {
	res, failure := r.Reserve(req, entry)
	if failure != nil {
		if failure.Code == "ERR_SIDECAR_BUSY" && entry.PriceSats == 0 && entry.Pricing != PricingSidecar {
			w.Header().Set("Retry-After", "1")
		}
		return failure
	}
	defer res.Release()
	return res.Forward(w, req, caller)
}

// Quote admits and forwards an unpaid request to a pricing=sidecar entry.
func (r *Registry) Quote(w http.ResponseWriter, req *http.Request, entry Entry, caller Caller) (int64, *Failure) {
	res, failure := r.Reserve(req, entry)
	if failure != nil {
		return 0, failure
	}
	defer res.Release()
	return res.Quote(w, req, caller)
}

// Reservation holds a slot on one admitted service generation. The caller
// must defer Release and use the reservation for at most one forward.
type Reservation struct {
	registry *Registry
	service  *service
	secret   string
	payment  bool
	body     []byte
	buffered bool
}

// Reserve checks the target, health, slot, declared body size and signing
// secret before the caller can charge or probe the side-car.
func (r *Registry) Reserve(req *http.Request, entry Entry) (*Reservation, *Failure) {
	return r.reserve(req, entry, false)
}

// ReservePayment keeps the admitted upstream and signing secret available
// through settlement, even if this generation stops accepting new traffic.
func (r *Registry) ReservePayment(req *http.Request, entry Entry) (*Reservation, *Failure) {
	return r.reserve(req, entry, true)
}

func (r *Registry) reserve(req *http.Request, entry Entry, payment bool) (*Reservation, *Failure) {
	_, rest := SplitPath(req.URL)
	fields := Fields{Method: req.Method, RawQuery: req.URL.RawQuery}
	if !safePath(rest) || !fields.singleLine() {
		return nil, BadPath()
	}
	var res *Reservation
	var failure *Failure
	err := withSidecarLock(req.Context(), r.path, true, func(bool) error {
		if !r.revisionCurrent(entry) {
			failure = Unavailable(http.StatusServiceUnavailable)
			return nil
		}
		return withSidecarLock(req.Context(), r.secrets.path, true, func(bool) error {
			res, failure = r.reserveSlot(req, entry, payment)
			return nil
		})
	})
	if err != nil {
		return nil, Unavailable(http.StatusServiceUnavailable)
	}
	return res, failure
}

func (r *Registry) reserveSlot(req *http.Request, entry Entry, payment bool) (*Reservation, *Failure) {
	r.mu.Lock()
	defer r.mu.Unlock()
	svc := r.services[entry.Name]
	if svc == nil || svc.blocked || svc.entry.revision != entry.revision || !svc.status.Healthy || req.Context().Err() != nil {
		return nil, Unavailable(http.StatusServiceUnavailable)
	}
	entry = svc.entry
	if r.inFlight[entry.Name] >= entry.MaxConcurrent {
		return nil, &Failure{http.StatusServiceUnavailable, "ERR_SIDECAR_BUSY", "Sidecar busy."}
	}
	if req.ContentLength > entry.MaxBodyBytes {
		return nil, BodyTooLarge()
	}
	secret, haveSecret := r.secrets.forEntry(entry)
	if !haveSecret {
		r.logger.Debug("sidecar secret unavailable", "name", entry.Name)
		return nil, Unavailable(http.StatusBadGateway)
	}
	r.inFlight[entry.Name]++
	return &Reservation{registry: r, service: svc, secret: secret, payment: payment}, nil
}

func (res *Reservation) Release() {
	res.registry.release(res.service.entry.Name)
}

// BufferBody reads and bounds the payload before payment. Quote and Forward
// reuse the same bytes, including when the incoming length was unknown.
func (res *Reservation) BufferBody(w http.ResponseWriter, req *http.Request) ([sha256.Size]byte, *Failure) {
	entry := res.service.entry
	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(entry.TimeoutSecs)*time.Second)
	defer cancel()
	body, failure := res.registry.readRequest(w, req, ctx, entry)
	if failure != nil {
		return [sha256.Size]byte{}, failure
	}
	res.body, res.buffered = body, true
	return sha256.Sum256(body), nil
}

// Forward dispatches through the admitted generation and slot.
func (res *Reservation) Forward(w http.ResponseWriter, req *http.Request, caller Caller) *Failure {
	return res.forward(w, req, caller, nil)
}

// Quote forwards an unpaid request through the reservation. When the
// side-car answers 402 with a valid price (quote, price.go), Quote returns
// that price and writes nothing, neither the side-car's headers nor its
// body: the node answers with its own challenge. Otherwise it is Forward,
// and a request that carries a payment is always Forward.
func (res *Reservation) Quote(w http.ResponseWriter, req *http.Request, caller Caller) (int64, *Failure) {
	if caller.Accepted || caller.SatoshisPaid != 0 || caller.Txid != "" {
		return 0, res.Forward(w, req, caller)
	}
	var price int64
	failure := res.forward(w, req, caller, &price)
	return price, failure
}

func (res *Reservation) forward(w http.ResponseWriter, req *http.Request, caller Caller, price *int64) *Failure {
	start := time.Now()
	r, svc := res.registry, res.service
	entry := svc.entry
	_, rest := SplitPath(req.URL)
	fields := Fields{Method: req.Method, RawQuery: req.URL.RawQuery, Caller: caller}
	if !safePath(rest) || !fields.singleLine() {
		return BadPath()
	}
	deadline := start.Add(time.Duration(entry.TimeoutSecs) * time.Second)
	workDeadline := deadline
	if clientDeadline, ok := req.Context().Deadline(); ok && clientDeadline.Before(workDeadline) {
		workDeadline = clientDeadline
	}
	generation := svc.generation
	if res.payment && caller.Accepted {
		// The slot owns this service snapshot until the paid attempt ends.
		// Retirement cancels probes and free forwards using the old entry.
		generation = context.Background()
	}
	ctx, cancel := context.WithDeadline(generation, workDeadline)
	defer cancel()
	stop := context.AfterFunc(req.Context(), cancel)
	defer stop()
	if req.Context().Err() != nil {
		cancel()
	}
	body := res.body
	if !res.buffered {
		var failure *Failure
		body, failure = r.readRequest(w, req, ctx, entry)
		if failure != nil {
			return failure
		}
	}
	requestID, err := randomHex(16)
	if err != nil {
		return r.forwardFailure(ctx, entry, "request ID", err)
	}
	path := (&url.URL{Path: entry.BasePath}).EscapedPath()
	if rest != "" {
		path = strings.TrimSuffix(path, "/") + rest
	}
	upstream, err := http.NewRequestWithContext(ctx, req.Method, entry.Upstream+path, bytes.NewReader(body))
	if err != nil {
		return r.forwardFailure(ctx, entry, "create request", err)
	}
	upstream.URL.RawQuery = req.URL.RawQuery
	upstream.Header = ForwardRequestHeaders(req.Header)
	fields.Method, fields.Path, fields.RequestID = upstream.Method, upstream.URL.EscapedPath(), requestID
	fields.Timestamp, fields.BodySHA256 = time.Now().Unix(), sha256.Sum256(body)
	setSignedHeaders(upstream.Header, res.secret, fields)

	if generation.Err() != nil {
		return Unavailable(http.StatusServiceUnavailable)
	}
	// Dial with the generation's context. A pooled Transport.RoundTrip
	// detaches cancellation from its dial so other requests can use the result.
	conn, err := r.transport.NewClientConn(ctx, upstream.URL.Scheme, upstream.URL.Host)
	if err != nil {
		return r.forwardFailure(ctx, entry, "upstream dial", err)
	}
	defer conn.Close()
	resp, err := conn.RoundTrip(upstream)
	if err != nil {
		return r.forwardFailure(ctx, entry, "upstream request", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPaymentRequired {
		if entry.Pricing != PricingSidecar {
			return Unavailable(http.StatusBadGateway)
		}
		return quote(resp.Header, entry, price)
	}
	if resp.StatusCode < 200 || resp.ContentLength > entry.MaxResponseBytes {
		return Unavailable(http.StatusBadGateway)
	}
	response, err := io.ReadAll(io.LimitReader(resp.Body, entry.MaxResponseBytes+1))
	if int64(len(response)) > entry.MaxResponseBytes {
		return Unavailable(http.StatusBadGateway)
	}
	if err != nil || ctx.Err() != nil {
		return r.forwardFailure(ctx, entry, "read response", err)
	}
	// The server clears the deadline after flushing any buffered bytes.
	_ = http.NewResponseController(w).SetWriteDeadline(maxTime(deadline, time.Now().Add(5*time.Second)))
	copyHeaders(w.Header(), resp.Header, responseHeaders)
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotModified {
		w.Header().Set("Content-Length", strconv.Itoa(len(response)))
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(response)
	return nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (r *Registry) release(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inFlight[name]--
	if r.inFlight[name] == 0 {
		delete(r.inFlight, name)
	}
}

func BodyTooLarge() *Failure {
	return &Failure{http.StatusRequestEntityTooLarge, "ERR_SIDECAR_BODY_TOO_LARGE", "Sidecar request body too large."}
}

func (r *Registry) readRequest(w http.ResponseWriter, req *http.Request, ctx context.Context, entry Entry) ([]byte, *Failure) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}
	deadline, _ := ctx.Deadline()
	controller := http.NewResponseController(w)
	if controller.SetReadDeadline(deadline) == nil {
		interrupted := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			_ = controller.SetReadDeadline(time.Now())
			close(interrupted)
		})
		defer func() {
			if !stop() {
				<-interrupted
			}
			_ = controller.SetReadDeadline(time.Time{})
		}()
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, entry.MaxBodyBytes))
	var limit *http.MaxBytesError
	if errors.As(err, &limit) {
		return nil, BodyTooLarge()
	}
	if err != nil || ctx.Err() != nil {
		return nil, r.forwardFailure(ctx, entry, "read request", err)
	}
	return body, nil
}

func (r *Registry) forwardFailure(ctx context.Context, entry Entry, stage string, err error) *Failure {
	var networkError net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		(errors.As(err, &networkError) && networkError.Timeout()) {
		r.logger.Debug("sidecar forward failed", "name", entry.Name, "upstream", entry.Upstream, "stage", stage, "detail", "timeout")
		return &Failure{http.StatusGatewayTimeout, "ERR_SIDECAR_TIMEOUT", "Sidecar request timed out."}
	}
	r.logger.Debug("sidecar forward failed", "name", entry.Name, "upstream", entry.Upstream, "stage", stage, "detail", netguard.ErrorClass(err))
	return Unavailable(http.StatusBadGateway)
}

// ForwardRequestHeaders returns the client headers visible upstream, before
// the node adds its signed receipt. Bound quotes use the same allowlist.
func ForwardRequestHeaders(src http.Header) http.Header {
	headers := make(http.Header)
	copyHeaders(headers, src, requestHeaders)
	if headers.Get("User-Agent") == "" {
		headers.Set("User-Agent", "")
	}
	return headers
}

func copyHeaders(dst, src http.Header, keys []string) {
	nominated := make(map[string]bool)
	for name, values := range src {
		if strings.EqualFold(name, "Connection") {
			for _, value := range values {
				for token := range strings.SplitSeq(value, ",") {
					nominated[strings.ToLower(strings.TrimSpace(token))] = true
				}
			}
		}
	}
	for _, key := range keys {
		if nominated[strings.ToLower(key)] {
			if key == "Content-Type" {
				dst[key] = nil // Suppress net/http's inferred response type.
			}
			continue
		}
		for _, value := range src.Values(key) {
			dst.Add(key, value)
		}
	}
}

func setSignedHeaders(header http.Header, secret string, f Fields) {
	header.Set(HeaderIdentityKey, f.IdentityKey)
	header.Set(HeaderSatoshisPaid, strconv.FormatInt(f.SatoshisPaid, 10))
	header.Set(HeaderPaymentAccepted, strconv.FormatBool(f.Accepted))
	header.Set(HeaderPaymentTxid, f.Txid)
	header.Set(HeaderRequestID, f.RequestID)
	header.Set(HeaderTimestamp, strconv.FormatInt(f.Timestamp, 10))
	header.Set(HeaderSignature, Sign(secret, f))
}

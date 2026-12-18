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

func badPath() *Failure {
	return &Failure{http.StatusBadRequest, "ERR_SIDECAR_BAD_PATH", "Invalid sidecar request target."}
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
func (r *Registry) Forward(w http.ResponseWriter, req *http.Request, entry Entry, caller Caller) *Failure {
	start := time.Now()
	_, rest := SplitPath(req.URL)
	fields := Fields{Method: req.Method, RawQuery: req.URL.RawQuery, Caller: caller}
	if !safePath(rest) || !fields.singleLine() {
		return badPath()
	}
	secret, haveSecret := r.secrets.Secret(entry.Name)
	r.mu.Lock()
	svc := r.services[entry.Name]
	if svc == nil || svc.entry.revision != entry.revision || !svc.status.Healthy {
		r.mu.Unlock()
		return Unavailable(http.StatusServiceUnavailable)
	}
	entry = svc.entry
	if r.inFlight[entry.Name] >= entry.MaxConcurrent {
		r.mu.Unlock()
		w.Header().Set("Retry-After", "1")
		return &Failure{http.StatusServiceUnavailable, "ERR_SIDECAR_BUSY", "Sidecar busy."}
	}
	r.inFlight[entry.Name]++
	r.mu.Unlock()
	defer r.release(entry.Name)

	deadline := start.Add(time.Duration(entry.TimeoutSecs) * time.Second)
	workDeadline := deadline
	if clientDeadline, ok := req.Context().Deadline(); ok && clientDeadline.Before(workDeadline) {
		workDeadline = clientDeadline
	}
	ctx, cancel := context.WithDeadline(svc.generation, workDeadline)
	defer cancel()
	stop := context.AfterFunc(req.Context(), cancel)
	defer stop()
	if req.Context().Err() != nil {
		cancel()
	}
	if !haveSecret {
		r.logger.Debug("sidecar secret unavailable", "name", entry.Name)
		return Unavailable(http.StatusBadGateway)
	}
	body, failure := r.readRequest(w, req, ctx, entry)
	if failure != nil {
		return failure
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
	copyHeaders(upstream.Header, req.Header, requestHeaders)
	if upstream.Header.Get("User-Agent") == "" {
		upstream.Header.Set("User-Agent", "")
	}
	fields.Method, fields.Path, fields.RequestID = upstream.Method, upstream.URL.EscapedPath(), requestID
	fields.Timestamp, fields.BodySHA256 = time.Now().Unix(), sha256.Sum256(body)
	setSignedHeaders(upstream.Header, secret, fields)

	if svc.generation.Err() != nil {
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

func (r *Registry) readRequest(w http.ResponseWriter, req *http.Request, ctx context.Context, entry Entry) ([]byte, *Failure) {
	tooLarge := Failure{http.StatusRequestEntityTooLarge, "ERR_SIDECAR_BODY_TOO_LARGE", "Sidecar request body too large."}
	if req.ContentLength > entry.MaxBodyBytes {
		return nil, &tooLarge
	}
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
		return nil, &tooLarge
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

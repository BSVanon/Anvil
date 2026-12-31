package sidecar

import (
	"bytes"
	"crypto/sha256"
	"io"
	"net/http"
	"time"
)

const (
	scopedRate  = 50
	scopedBurst = 100
	scopedAbort = "aborted"
)

// ScopedRoute describes a match on the node API. An empty scope denies it.
type ScopedRoute struct {
	Pattern string
	Scope   string
	MaxBody int64
	Stream  bool
	Serve   func(http.ResponseWriter, *http.Request, ScopedGrant)
}

// SetScopedRoutes installs the API resolver before the first registry Load.
func (c *Control) SetScopedRoutes(resolve func(*http.Request) ScopedRoute) {
	c.scopedRoutes = resolve
}

func (c *Control) serveScoped(w http.ResponseWriter, r *http.Request) {
	var route ScopedRoute
	if r.RequestURI != "*" {
		route = c.scopedRoutes(r)
	}
	audit := &scopedResponse{ResponseWriter: w}
	logCall := func(status any, stream string) {
		c.registry.logger.Info("sidecar scoped call", "method", scopedMethod(r.Method),
			"route", route.Pattern, "status", scopedStatusLabel(status), "stream", stream)
	}
	completed := false
	defer func() {
		var status any = audit.status
		if audit.status == 0 {
			status = scopedAbort
			if completed {
				status = http.StatusOK
			}
		}
		phase := ""
		if audit.opened {
			phase = "end"
		}
		logCall(status, phase)
	}()

	// Header authentication (including the scope, timestamp, advertised digest
	// MAC and replay check) and rate admission precede any body limit or read.
	// Fixed 401 or rate 429 therefore wins over 413, even for oversized bodies.
	grant, headers, hash, status := c.admitScoped(r, route.Scope, time.Now())
	if status != 0 {
		code := "ERR_SIDECAR_AUTH"
		if status == http.StatusTooManyRequests {
			code = "ERR_SIDECAR_RATE"
		}
		rejectScopedBody(audit, r, status, code)
		return
	}

	body, release, ok := c.scopedBody(audit, r, grant.Name(), route.MaxBody)
	if !ok {
		return
	}
	defer release()
	if sha256.Sum256(body) != hash || !grant.Valid(route.Scope) {
		controlError(audit, http.StatusUnauthorized, "ERR_SIDECAR_AUTH")
		return
	}
	if route.Stream {
		ctx, finish := c.reserveScopedStream(r.Context(), grant)
		switch {
		case ctx == nil:
			controlError(audit, http.StatusUnauthorized, "ERR_SIDECAR_AUTH")
			return
		case finish == nil:
			controlError(audit, http.StatusTooManyRequests, "ERR_SIDECAR_STREAM_LIMIT")
			return
		}
		defer finish()
		r = r.WithContext(ctx)
		audit.onOpen = func(status int) { logCall(status, "open") }
	}
	r.Header = headers
	r.Trailer = nil
	r.TransferEncoding = nil
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	route.Serve(audit, r, grant)
	completed = true
}

type scopedBucket struct {
	last   time.Time
	tokens float64
}

func (c *Control) allowScopedLocked(name string, now time.Time, rate, burst int) bool {
	if c.scopedBuckets == nil {
		c.scopedBuckets = make(map[string]scopedBucket)
	}
	bucket, exists := c.scopedBuckets[name]
	if !exists {
		bucket = scopedBucket{last: now, tokens: float64(burst)}
	} else if now.After(bucket.last) {
		bucket.tokens = min(float64(burst), bucket.tokens+now.Sub(bucket.last).Seconds()*float64(rate))
		bucket.last = now
	}
	allow := bucket.tokens >= 1
	if allow {
		bucket.tokens--
	}
	c.scopedBuckets[name] = bucket
	return allow
}

func scopedMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return method
	default:
		return "OTHER"
	}
}

func scopedStatusLabel(status any) string {
	switch status := status.(type) {
	case int:
		switch status {
		case http.StatusOK:
			return "200"
		case http.StatusCreated:
			return "201"
		case http.StatusNoContent:
			return "204"
		case http.StatusPartialContent:
			return "206"
		case http.StatusMovedPermanently:
			return "301"
		case http.StatusFound:
			return "302"
		case http.StatusNotModified:
			return "304"
		case http.StatusBadRequest:
			return "400"
		case http.StatusUnauthorized:
			return "401"
		case http.StatusForbidden:
			return "403"
		case http.StatusNotFound:
			return "404"
		case http.StatusMethodNotAllowed:
			return "405"
		case http.StatusConflict:
			return "409"
		case http.StatusRequestEntityTooLarge:
			return "413"
		case http.StatusUnsupportedMediaType:
			return "415"
		case http.StatusUnprocessableEntity:
			return "422"
		case http.StatusTooManyRequests:
			return "429"
		case 499:
			return "499"
		case http.StatusInternalServerError:
			return "500"
		case http.StatusNotImplemented:
			return "501"
		case http.StatusBadGateway:
			return "502"
		case http.StatusServiceUnavailable:
			return "503"
		case http.StatusGatewayTimeout:
			return "504"
		}
		switch status / 100 {
		case 1:
			return "1xx"
		case 2:
			return "2xx"
		case 3:
			return "3xx"
		case 4:
			return "4xx"
		case 5:
			return "5xx"
		}
	case string:
		if status == scopedAbort {
			return scopedAbort
		}
	}
	return "unknown"
}

type scopedResponse struct {
	http.ResponseWriter
	status int
	onOpen func(int)
	opened bool
}

func (w *scopedResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *scopedResponse) WriteHeader(status int) {
	final := w.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols)
	if final && w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	w.ResponseWriter.WriteHeader(status)
	if !final {
		return
	}
	w.status = status
	if w.onOpen != nil && status == http.StatusOK && w.Header().Get("Content-Type") == "text/event-stream" {
		w.opened = true
		w.onOpen(status)
	}
}

func (w *scopedResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *scopedResponse) Flush() { _ = w.FlushError() }

func (w *scopedResponse) FlushError() error {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

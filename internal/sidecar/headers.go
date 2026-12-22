package sidecar

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/idna"
)

var requestHeaders = []string{
	"Content-Type", "Accept", "Accept-Language", "If-None-Match", "If-Modified-Since", "User-Agent",
}

var responseHeaders = []string{
	"Content-Type", "Cache-Control", "ETag", "Last-Modified", "Content-Language", "Content-Disposition",
}

const (
	maxHeaderNames         = 16
	maxHeaderNameBytes     = 1024
	maxResponseHeaderLines = 32
	maxResponseHeaderBytes = 8 << 10
)

// InvalidHeadersCode is the public code for a rejected header allowlist.
const InvalidHeadersCode = "ERR_SIDECAR_INVALID_HEADERS"

var ErrInvalidHeaders = errors.New(InvalidHeadersCode)

func (e Entry) validateHeaderLists(legacy bool) error {
	for _, names := range [][]string{e.RequestHeaders, e.ResponseHeaders} {
		if len(names) > maxHeaderNames {
			return ErrInvalidHeaders
		}
		seen := make(map[string]bool, len(names))
		bytes := 0
		for _, name := range names {
			bytes += len(name)
			if bytes > maxHeaderNameBytes || !httpguts.ValidHeaderFieldName(name) {
				return ErrInvalidHeaders
			}
			key := strings.ToLower(name)
			if seen[key] || (neverForwardHeader(key) && !(legacy && newlyProhibitedHeader(key))) {
				return ErrInvalidHeaders
			}
			seen[key] = true
		}
	}
	return nil
}

func neverForwardHeader(key string) bool {
	switch key {
	case "authorization", "cookie", "cookie2", "set-cookie", "set-cookie2", "x-app-token",
		"connection", "keep-alive", "te", "trailer", "transfer-encoding", "upgrade", "http2-settings",
		"host", "content-length", "x402-challenge", "x402-proof", "x402-receipt", "refresh":
		return true
	}
	// BRC-105 §5.2 and §6.5 use x-bsv-* fields. Anvil's own credentials,
	// receipts, and CORS policy are also generated or consumed at the node.
	return newlyProhibitedHeader(key) || strings.HasPrefix(key, "proxy-") || strings.HasPrefix(key, "x-bsv-") ||
		strings.HasPrefix(key, "x-anvil-") || strings.HasPrefix(key, "access-control-")
}

// These names were allowed in v3.10.1 state. All writes use the current rules.
func newlyProhibitedHeader(key string) bool {
	switch key {
	case "payment-signature", "payment-required", "payment-response", "www-authenticate",
		"authentication-info", "x-accel-redirect":
		return true
	}
	return false
}

func (e *Entry) dropProhibitedHeaders() []string {
	var dropped []string
	drop := func(name string) bool {
		if !newlyProhibitedHeader(strings.ToLower(name)) {
			return false
		}
		canonical := http.CanonicalHeaderKey(name)
		if !slices.Contains(dropped, canonical) {
			dropped = append(dropped, canonical)
		}
		return true
	}
	e.RequestHeaders = slices.DeleteFunc(e.RequestHeaders, drop)
	e.ResponseHeaders = slices.DeleteFunc(e.ResponseHeaders, drop)
	return dropped
}

// ForwardRequestHeaders returns the client headers visible upstream before the
// node adds its signed receipt. Bound quotes use the same allowlist.
func (e Entry) ForwardRequestHeaders(src http.Header) http.Header {
	headers := selectHeaders(src, requestHeaders, e.RequestHeaders)
	if headers.Get("User-Agent") == "" {
		headers.Set("User-Agent", "")
	}
	return headers
}

func (e Entry) forwardResponseHeaders(req *http.Request, src http.Header) (http.Header, bool) {
	headers := selectHeaders(src, responseHeaders, e.ResponseHeaders)
	if len(e.ResponseHeaders) == 0 {
		return headers, true
	}
	if values := headers.Values("Location"); len(values) != 1 || !validLocation(req, e.Name, values[0]) {
		headers.Del("Location")
	}
	lines, bytes := 0, 0
	for key, values := range headers {
		for _, value := range values {
			lines++
			bytes += len(key) + len(value) + len(": \r\n")
			if lines > maxResponseHeaderLines || bytes > maxResponseHeaderBytes {
				return nil, false
			}
		}
	}
	return headers, true
}

func selectHeaders(src http.Header, defaults, extra []string) http.Header {
	nominated := connectionOptions(src)
	dst := make(http.Header)
	for _, names := range [2][]string{defaults, extra} {
		for _, name := range names {
			key := http.CanonicalHeaderKey(name)
			lower := strings.ToLower(key)
			if nominated[lower] {
				if key == "Content-Type" {
					dst[key] = nil // Suppress net/http's inferred response type.
				}
				continue
			}
			if values := src.Values(key); len(values) != 0 && !neverForwardHeader(lower) {
				dst[key] = slices.Clone(values)
			}
		}
	}
	return dst
}

func connectionOptions(src http.Header) map[string]bool {
	nominated := make(map[string]bool)
	for name, values := range src {
		if !strings.EqualFold(name, "Connection") {
			continue
		}
		for _, value := range values {
			for token := range strings.SplitSeq(value, ",") {
				nominated[strings.ToLower(strings.TrimSpace(token))] = true
			}
		}
	}
	return nominated
}

func appendResponseHeaders(dst, src http.Header) {
	for key, values := range src {
		if values == nil {
			dst[key] = nil
			continue
		}
		dst[key] = append(dst[key], values...)
	}
}

type publicURLKey struct{}

// WithPublicURL supplies the node's configured public URL for worker redirects.
func WithPublicURL(req *http.Request, publicURL string) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), publicURLKey{}, publicURL))
}

func validLocation(req *http.Request, name, value string) bool {
	if value == "" || strings.HasPrefix(value, "//") || strings.ContainsAny(value, "\\ \t\r\n") {
		return false
	}
	ref, err := url.Parse(value)
	if err != nil || ref.Opaque != "" || ref.User != nil {
		return false
	}
	if ref.IsAbs() {
		publicURL, _ := req.Context().Value(publicURLKey{}).(string)
		origin, err := url.Parse(publicURL)
		if err != nil || origin.Hostname() == "" || origin.User != nil ||
			(origin.Scheme != "http" && origin.Scheme != "https") || ref.Scheme != origin.Scheme ||
			!sameOriginAuthority(ref, origin) {
			return false
		}
	}
	base := url.URL{Path: req.URL.Path, RawPath: req.URL.RawPath}
	path := base.ResolveReference(ref).EscapedPath()
	return strings.HasPrefix(path, "/svc/"+name+"/") && safePath(path)
}

func sameOriginAuthority(a, b *url.URL) bool {
	left, right := a.Hostname(), b.Hostname()
	port := originPort(a)
	if left == "" || right == "" || port == 0 || port != originPort(b) {
		return false
	}
	leftIP, leftErr := netip.ParseAddr(left)
	rightIP, rightErr := netip.ParseAddr(right)
	if leftErr == nil || rightErr == nil {
		return leftErr == nil && rightErr == nil && leftIP == rightIP
	}
	if strings.HasPrefix(a.Host, "[") || strings.HasPrefix(b.Host, "[") {
		return false
	}
	leftASCII, leftErr := idna.Lookup.ToASCII(left)
	rightASCII, rightErr := idna.Lookup.ToASCII(right)
	return leftErr == nil && rightErr == nil && leftASCII == rightASCII
}

func originPort(u *url.URL) uint64 {
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return 0
		}
		return n
	}
	if u.Scheme == "https" {
		return 443
	}
	return 80
}

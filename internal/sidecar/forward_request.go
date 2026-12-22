package sidecar

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (res *Reservation) upstreamRequest(ctx context.Context, req *http.Request, rest string, body io.Reader) (*http.Request, error) {
	entry := res.service.entry
	path := (&url.URL{Path: entry.BasePath}).EscapedPath()
	if rest != "" {
		path = strings.TrimSuffix(path, "/") + rest
	}
	upstream, err := http.NewRequestWithContext(ctx, req.Method, entry.Upstream+path, body)
	if err != nil {
		return nil, err
	}
	upstream.URL.RawQuery = req.URL.RawQuery
	upstream.Header = entry.ForwardRequestHeaders(req.Header)
	if res.stream {
		stripWebSocketHeaders(upstream.Header)
	}
	return upstream, nil
}

func (res *Reservation) signUpstream(upstream *http.Request, fields Fields, body []byte) error {
	requestID, err := randomHex(16)
	if err != nil {
		return err
	}
	fields.Method, fields.Path, fields.RequestID = upstream.Method, upstream.URL.EscapedPath(), requestID
	fields.Timestamp, fields.BodySHA256 = time.Now().Unix(), sha256.Sum256(body)
	setSignedHeaders(upstream.Header, res.secret, fields)
	return nil
}

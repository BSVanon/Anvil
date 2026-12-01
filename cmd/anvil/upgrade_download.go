package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

const (
	githubAPIMaxBytes    int64 = 1 << 20
	checksumsMaxBytes    int64 = 64 << 10
	signatureMaxBytes    int64 = 4 << 10
	binaryMaxBytes       int64 = 256 << 20
	metadataRequestLimit       = 30 * time.Second
	binaryRequestLimit         = 30 * time.Minute
	binaryStallLimit           = 2 * time.Minute
)

type httpStatusError struct {
	status int
	url    string
}

func (err *httpStatusError) Error() string {
	return fmt.Sprintf("server returned %d for %s", err.status, err.url)
}

func isHTTPStatus(err error, status int) bool {
	var statusErr *httpStatusError
	return errors.As(err, &statusErr) && statusErr.status == status
}

func newBinaryHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	transport.TLSHandshakeTimeout = 30 * time.Second
	transport.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{Transport: transport, CheckRedirect: httpsRedirectOnly}
}

func newUpgradeMetadataHTTPClient() *http.Client {
	return &http.Client{CheckRedirect: httpsRedirectOnly}
}

func httpsRedirectOnly(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return http.ErrUseLastResponse
	}
	for _, previous := range via {
		if previous.URL.Scheme != "https" {
			return http.ErrUseLastResponse
		}
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

func downloadBytes(client *http.Client, url, resource string, limit int64, timeout time.Duration) ([]byte, error) {
	contents, _, err := downloadBytesAndHeaders(client, url, resource, limit, timeout)
	return contents, err
}

func downloadBytesAndHeaders(client *http.Client, url, resource string, limit int64, timeout time.Duration) ([]byte, http.Header, error) {
	if client == nil {
		return nil, nil, errors.New("HTTP client is nil")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, nil, fmt.Errorf("%s request exceeded %s: %w", resource, timeout, ctx.Err())
		}
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, &httpStatusError{status: resp.StatusCode, url: url}
	}
	if contentLength := declaredContentLength(resp); contentLength > limit {
		return nil, nil, fmt.Errorf("%s is too large: Content-Length %d exceeds %d bytes", resource, contentLength, limit)
	}
	contents, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, nil, fmt.Errorf("%s request exceeded %s: %w", resource, timeout, ctx.Err())
		}
		return nil, nil, err
	}
	if int64(len(contents)) > limit {
		return nil, nil, fmt.Errorf("%s is too large: exceeds %d bytes", resource, limit)
	}
	return contents, resp.Header.Clone(), nil
}

func downloadTo(client *http.Client, url string, dst io.Writer, limit int64, overall, stall time.Duration) (int64, error) {
	if client == nil {
		return 0, errors.New("HTTP client is nil")
	}
	ctx, cancel := context.WithTimeout(context.Background(), overall)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return 0, fmt.Errorf("binary download exceeded %s: %w", overall, ctx.Err())
		}
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, &httpStatusError{status: resp.StatusCode, url: url}
	}
	if contentLength := declaredContentLength(resp); contentLength > limit {
		return 0, fmt.Errorf("binary is too large: Content-Length %d exceeds %d bytes", contentLength, limit)
	}
	reader := &stallReader{ctx: ctx, body: resp.Body, timeout: stall, lastProgress: time.Now()}
	written, err := io.Copy(dst, io.LimitReader(reader, limit+1))
	if err != nil {
		if errors.Is(err, errDownloadStalled) {
			return written, fmt.Errorf("binary download stalled for %s: %w", stall, err)
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return written, fmt.Errorf("binary download exceeded %s: %w", overall, ctx.Err())
		}
		return written, err
	}
	if written > limit {
		return written, fmt.Errorf("binary is too large: exceeds %d bytes", limit)
	}
	return written, nil
}

var errDownloadStalled = errors.New("no body bytes received")

func declaredContentLength(resp *http.Response) int64 {
	if encoded := resp.Header.Get("Content-Length"); encoded != "" {
		if parsed, err := strconv.ParseInt(encoded, 10, 64); err == nil {
			return parsed
		}
	}
	return resp.ContentLength
}

type readResult struct {
	n   int
	err error
}

type stallReader struct {
	ctx          context.Context
	body         io.ReadCloser
	timeout      time.Duration
	lastProgress time.Time
}

func (reader *stallReader) Read(buffer []byte) (int, error) {
	remaining := reader.timeout - time.Since(reader.lastProgress)
	if remaining <= 0 {
		_ = reader.body.Close()
		return 0, errDownloadStalled
	}
	result := make(chan readResult, 1)
	go func() {
		n, err := reader.body.Read(buffer)
		result <- readResult{n: n, err: err}
	}()
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-reader.ctx.Done():
		_ = reader.body.Close()
		return 0, reader.ctx.Err()
	case <-timer.C:
		_ = reader.body.Close()
		return 0, errDownloadStalled
	case read := <-result:
		if read.n > 0 {
			reader.lastProgress = time.Now()
		}
		return read.n, read.err
	}
}

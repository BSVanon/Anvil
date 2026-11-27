package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type endlessZeroReader struct{}

func (endlessZeroReader) Read(buffer []byte) (int, error) {
	for i := range buffer {
		buffer[i] = 0
	}
	return len(buffer), nil
}

func sizedUpgradeClient(size int64, knownLength bool) *http.Client {
	return &http.Client{Transport: upgradeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		contentLength := int64(-1)
		body := io.NopCloser(io.LimitReader(endlessZeroReader{}, size))
		if knownLength {
			contentLength = size
			body = io.NopCloser(strings.NewReader(""))
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			Body:          body,
			Header:        make(http.Header),
			ContentLength: contentLength,
			Request:       req,
		}, nil
	})}
}

func TestMetadataCapsRejectContentLengthAndChunkedBodies(t *testing.T) {
	resources := []struct {
		name  string
		limit int64
	}{
		{name: "GitHub API response", limit: githubAPIMaxBytes},
		{name: "checksums.txt", limit: checksumsMaxBytes},
		{name: "checksums.txt.sig", limit: signatureMaxBytes},
	}
	for _, resource := range resources {
		for _, knownLength := range []bool{true, false} {
			mode := "chunked"
			if knownLength {
				mode = "content-length"
			}
			t.Run(resource.name+"/"+mode, func(t *testing.T) {
				client := sizedUpgradeClient(resource.limit+1, knownLength)
				_, err := downloadBytes(client, "https://release.test/metadata", resource.name, resource.limit, time.Second)
				if err == nil || !strings.Contains(err.Error(), "too large") {
					t.Fatalf("oversize error = %v", err)
				}
			})
		}
	}
}

func TestBinaryCapRejectsContentLengthAndChunkedBodies(t *testing.T) {
	for _, knownLength := range []bool{true, false} {
		mode := "chunked"
		if knownLength {
			mode = "content-length"
		}
		t.Run(mode, func(t *testing.T) {
			client := sizedUpgradeClient(binaryMaxBytes+1, knownLength)
			_, err := downloadTo(client, "https://release.test/anvil", io.Discard, binaryMaxBytes, 10*time.Second, time.Second)
			if err == nil || !strings.Contains(err.Error(), "binary is too large") {
				t.Fatalf("oversize binary error = %v", err)
			}
		})
	}
}

func TestBinaryDownloadStallLimit(t *testing.T) {
	reader, writer := io.Pipe()
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})
	client := &http.Client{Transport: upgradeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Body:          reader,
			Header:        make(http.Header),
			ContentLength: -1,
			Request:       req,
		}, nil
	})}
	_, err := downloadTo(client, "https://release.test/anvil", io.Discard, binaryMaxBytes, time.Second, 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("stall error = %v", err)
	}
}

type slowBody struct {
	delay time.Duration
	done  chan struct{}
	once  sync.Once
}

func (body *slowBody) Read(buffer []byte) (int, error) {
	select {
	case <-time.After(body.delay):
		buffer[0] = 1
		return 1, nil
	case <-body.done:
		return 0, io.ErrClosedPipe
	}
}

func (body *slowBody) Close() error {
	body.once.Do(func() { close(body.done) })
	return nil
}

func TestBinaryDownloadOverallDeadline(t *testing.T) {
	client := &http.Client{Transport: upgradeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Body:          &slowBody{delay: 5 * time.Millisecond, done: make(chan struct{})},
			Header:        make(http.Header),
			ContentLength: -1,
			Request:       req,
		}, nil
	})}
	_, err := downloadTo(client, "https://release.test/anvil", io.Discard, binaryMaxBytes, 30*time.Millisecond, 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("overall deadline error = %v", err)
	}
}

type contextBody struct {
	ctx context.Context
}

func (body *contextBody) Read([]byte) (int, error) {
	<-body.ctx.Done()
	return 0, body.ctx.Err()
}

func (*contextBody) Close() error { return nil }

func TestMetadataRequestDeadline(t *testing.T) {
	client := &http.Client{Transport: upgradeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Body:          &contextBody{ctx: req.Context()},
			Header:        make(http.Header),
			ContentLength: -1,
			Request:       req,
		}, nil
	})}
	_, err := downloadBytes(client, "https://release.test/checksums.txt", "checksums.txt", checksumsMaxBytes, 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("metadata deadline error = %v", err)
	}
}

func TestProductionBinaryClientHasTransportLimitsButNoClientTimeout(t *testing.T) {
	deps := productionUpgradeArtifactDeps()
	if deps.binaryClient == nil || deps.binaryClient.Timeout != 0 {
		t.Fatalf("binary client timeout = %v, want zero", deps.binaryClient)
	}
	transport, ok := deps.binaryClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("binary transport type = %T", deps.binaryClient.Transport)
	}
	if transport.TLSHandshakeTimeout != 30*time.Second || transport.ResponseHeaderTimeout != 60*time.Second {
		t.Fatalf("TLS/header timeouts = %v/%v", transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout)
	}
	if metadataRequestLimit != 30*time.Second || binaryRequestLimit != 30*time.Minute || binaryStallLimit != 2*time.Minute {
		t.Fatalf("unexpected production deadlines: metadata=%v binary=%v stall=%v", metadataRequestLimit, binaryRequestLimit, binaryStallLimit)
	}
}

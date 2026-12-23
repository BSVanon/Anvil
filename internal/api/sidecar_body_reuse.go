package api

import (
	"io"
	"net/http"
	"sync/atomic"
)

// sidecarReusableBody lets the outer request keep its HTTP/1.1 connection.
// serveSidecar hands the BRC-31 chain a copy of the request (to carry the
// entry), and the body bound reads and closes the network body through that
// copy while the outer request still points at it. The outer unread-body
// probe (serveAndAbandonUnread) would then read a closed body, treat it as
// abandoned and make the server close the connection after every signed
// forward with a body. Once the wrapped body has been read to its end, a read
// after Close answers io.EOF, as it does for an ordinary signed route. A body
// that was not read to its end still fails the probe.
type sidecarReusableBody struct {
	io.ReadCloser
	length int64
	read   atomic.Int64
	ended  atomic.Bool
	closed atomic.Bool
}

func (b *sidecarReusableBody) Read(p []byte) (int, error) {
	if b.closed.Load() && b.ended.Load() {
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(p)
	if total := b.read.Add(int64(n)); err == io.EOF || (b.length >= 0 && total >= b.length) {
		b.ended.Store(true)
	}
	return n, err
}

func (b *sidecarReusableBody) Close() error {
	b.closed.Store(true)
	return b.ReadCloser.Close()
}

// keepSidecarConnection installs the wrapper on a request that has a body.
func keepSidecarConnection(r *http.Request) {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return
	}
	r.Body = &sidecarReusableBody{ReadCloser: r.Body, length: r.ContentLength}
}

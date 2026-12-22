package sidecar

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

const wsProtocolHeader = "Sec-WebSocket-Protocol"

// WebSocketRequested detects the HTTP/1.1 WebSocket upgrade intent.
func WebSocketRequested(req *http.Request) bool {
	return httpguts.HeaderValuesContainsToken(req.Header.Values("Upgrade"), "websocket")
}

func stripWebSocketHeaders(h http.Header) {
	for key := range h {
		if strings.HasPrefix(strings.ToLower(key), "sec-websocket-") {
			delete(h, key)
		}
	}
}

func webSocketRefused() *Failure {
	return &Failure{http.StatusBadRequest, "ERR_SIDECAR_WEBSOCKET", "Sidecar WebSocket upgrade refused."}
}

func webSocketRequest(req *http.Request) (string, []string, bool) {
	nominated := connectionOptions(req.Header)
	if req.Method != http.MethodGet || req.ProtoMajor != 1 || req.ProtoMinor != 1 ||
		req.ContentLength != 0 || len(req.TransferEncoding) != 0 || !nominated["upgrade"] ||
		nominated["sec-websocket-key"] || nominated["sec-websocket-version"] || nominated["sec-websocket-protocol"] ||
		len(req.Header.Values("Sec-WebSocket-Key")) != 1 || len(req.Header.Values("Sec-WebSocket-Version")) != 1 ||
		req.Header.Get("Sec-WebSocket-Version") != "13" {
		return "", nil, false
	}
	key := req.Header.Get("Sec-WebSocket-Key")
	decoded, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(decoded) != 16 || base64.StdEncoding.EncodeToString(decoded) != key {
		return "", nil, false
	}
	var protocols []string
	seen := make(map[string]bool)
	size := 0
	for _, line := range req.Header.Values(wsProtocolHeader) {
		size += len(line)
		if size > maxResponseHeaderBytes {
			return "", nil, false
		}
		for value := range strings.SplitSeq(line, ",") {
			value = strings.TrimSpace(value)
			if !httpguts.ValidHeaderFieldName(value) || seen[value] {
				return "", nil, false
			}
			seen[value] = true
			protocols = append(protocols, value)
		}
	}
	return key, protocols, true
}

func webSocketResponse(resp *http.Response, key string, protocols []string) (string, bool) {
	// RFC 6455 §4.2.2 defines the accept value over the client's key.
	accept := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	nominated := connectionOptions(resp.Header)
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		len(resp.Header.Values("Upgrade")) != 1 || !nominated["upgrade"] ||
		nominated["sec-websocket-accept"] || nominated["sec-websocket-protocol"] ||
		len(resp.Header.Values("Sec-WebSocket-Accept")) != 1 ||
		resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(accept[:]) ||
		len(resp.Header.Values("Sec-WebSocket-Extensions")) != 0 {
		return "", false
	}
	switch selected := resp.Header.Values(wsProtocolHeader); {
	case len(selected) == 0:
		return "", true
	case len(selected) == 1 && slices.Contains(protocols, selected[0]):
		return selected[0], true
	default:
		return "", false
	}
}

// TunnelWebSocket relays the validated upgrade and copies the opaque bytes in
// both directions. The side-car and client own any protocol on those bytes.
func (r *Registry) TunnelWebSocket(w http.ResponseWriter, req *http.Request, entry Entry) (failure *Failure) {
	if !entry.WebSocket || !entry.openStreamAllowed() {
		return webSocketRefused()
	}
	key, protocols, ok := webSocketRequest(req)
	if !ok {
		return webSocketRefused()
	}
	origin, ok := entry.webSocketOrigin(req)
	if !ok {
		refusal := webSocketRefused()
		refusal.Status = http.StatusForbidden
		return refusal
	}
	defer func() { failure = neutralUpstreamFailure(req, failure) }()
	res, failure := r.Reserve(req, entry)
	if failure != nil {
		if failure.Code == "ERR_SIDECAR_BUSY" {
			w.Header().Set("Retry-After", "1")
		}
		return failure
	}
	defer res.Release()
	stream := res.startStream(req, false)
	if stream == nil {
		w.Header().Set("Retry-After", "1")
		return sidecarBusy()
	}
	defer stream.stop()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	_, rest := SplitPath(req.URL)
	upstream, err := res.upstreamRequest(stream, req, rest, nil)
	if err != nil {
		return stream.failure()
	}
	upstream.Header.Set("Connection", "Upgrade")
	upstream.Header.Set("Upgrade", "websocket")
	upstream.Header.Set("Sec-WebSocket-Key", key)
	upstream.Header.Set("Sec-WebSocket-Version", "13")
	if origin != "" {
		upstream.Header.Set("Origin", origin)
	}
	if len(protocols) != 0 {
		upstream.Header.Set(wsProtocolHeader, strings.Join(protocols, ", "))
	}
	if _, stamp, err := readState(statePath(r.path)); err != nil || stamp == (fileStamp{}) || stream.Err() != nil {
		return Unavailable(http.StatusServiceUnavailable)
	}
	conn, err := r.transport.NewClientConn(stream, upstream.URL.Scheme, upstream.URL.Host)
	if err != nil {
		return stream.failure()
	}
	defer conn.Close()
	resp, err := conn.RoundTrip(upstream)
	if err != nil {
		return stream.failure()
	}
	defer resp.Body.Close()
	protocol, valid := webSocketResponse(resp, key, protocols)
	worker, writable := resp.Body.(io.ReadWriteCloser)
	headers, allowed := entry.forwardResponseHeaders(req, resp.Header)
	if !valid || !writable || !allowed || stream.Err() != nil {
		return stream.failure()
	}
	stripWebSocketHeaders(headers)
	headers.Set("Connection", "Upgrade")
	headers.Set("Upgrade", "websocket")
	headers.Set("Sec-WebSocket-Accept", resp.Header.Get("Sec-WebSocket-Accept"))
	if protocol != "" {
		headers.Set(wsProtocolHeader, protocol)
	}
	client, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return webSocketRefused()
	}
	defer client.Close()
	stop := context.AfterFunc(stream, func() {
		_ = client.Close()
		_ = worker.Close()
	})
	defer stop()
	_ = client.SetDeadline(time.Time{})
	// Closing the sockets on stream cancellation also bounds this flush.
	reply := w.Header().Clone()
	appendResponseHeaders(reply, headers)
	if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n"); err != nil {
		return nil
	}
	if err := reply.Write(rw); err != nil {
		return nil
	}
	if _, err := rw.WriteString("\r\n"); err != nil {
		return nil
	}
	if err := rw.Flush(); err != nil {
		return nil
	}
	stream.activity()
	done := make(chan struct{}, 1)
	go func() {
		_, _ = io.Copy(worker, streamReader{Reader: rw.Reader, stream: stream})
		_ = client.Close()
		_ = worker.Close()
		done <- struct{}{}
	}()
	_, _ = io.Copy(client, streamReader{Reader: worker, stream: stream})
	_ = client.Close()
	_ = worker.Close()
	<-done
	return nil
}

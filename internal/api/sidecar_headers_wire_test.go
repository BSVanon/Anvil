package api

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

type sidecarWireExchange struct {
	Request  string
	Response string
}

func TestSidecarDefaultHeadersWire(t *testing.T) {
	// Unscoped exchanges were captured on 17aea601. The scoped exchanges
	// expect the node's neutral 404, including the retained receipt when paid.
	golden, err := os.ReadFile("testdata/sidecar_headers_wire_17aea601.json")
	require.NoError(t, err)
	var before map[string]sidecarWireExchange
	require.NoError(t, json.Unmarshal(golden, &before))

	for _, tc := range []struct {
		name, method string
		upstream     int
		paid, scoped bool
	}{
		{"get", http.MethodGet, 200, false, false},
		{"post", http.MethodPost, 201, false, false},
		{"upstream-error", http.MethodGet, 402, false, false},
		{"worker-500", http.MethodGet, 500, false, false},
		{"paid", http.MethodPost, 200, true, false},
		{"scoped-error", http.MethodGet, 500, false, true},
		{"scoped-paid-error", http.MethodPost, 500, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker, forwarded := sidecarWireWorker(t, tc.upstream)
			registry, secrets := runSidecarRegistry(t, worker.URL, func(e *sidecar.Entry) {
				e.Auth = "none"
				if tc.paid {
					e.PriceSats = 7
				}
			})
			srv := testServer(t)
			srv.SetSidecars(registry)
			if tc.scoped {
				srv.ContentServer().SetServePolicy(content.ServeScoped, adminTxScope{})
			}
			var payment map[string]string
			if tc.paid {
				fix := newBRC121Fix(t, 7)
				fix.now = time.Unix(1767225600, 0)
				srv.paymentGate = fix.pg
				payment = fix.payment(t, 8, brc121Pay{})
			}
			node := httptest.NewServer(srv.Handler())
			defer node.Close()

			var body io.Reader
			if tc.method == http.MethodPost {
				body = strings.NewReader(`{"sample":true}`)
			}
			req, err := http.NewRequestWithContext(t.Context(), tc.method, node.URL+"/svc/x/current", body)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Add("Accept", "text/plain")
			req.Header.Add("Accept", "application/json")
			req.Header.Set("Accept-Language", "en")
			req.Header.Set("If-None-Match", `"old"`)
			req.Header.Set("Range", "bytes=0-1")
			req.Header.Set("Cookie", "sample=private")
			req.Header.Set("X-Sample", "client")
			for key, value := range payment {
				req.Header.Set(key, value)
			}

			reply := rawSidecarWireReply(t, node, req)
			responseHead, responseBody, ok := strings.Cut(reply, "\r\n\r\n")
			require.True(t, ok, "response header framing: %q", reply)
			response := maskSidecarWireValue(t, responseHead+"\r\n\r\n",
				`(?mi)^Date:[ \t]*([a-z]{3}, [0-9]{2} [a-z]{3} [0-9]{4} [0-9:]{8}) GMT[ \t]*\r$`, "<date>")

			var captured sidecarWireRequest
			select {
			case captured = <-forwarded:
			default:
				t.Fatalf("no forwarded request, node replied %q", reply)
			}
			// Parse a copy for the signature check. The comparison uses the captured bytes.
			upstream, err := http.ReadRequest(bufio.NewReader(strings.NewReader(captured.head)))
			require.NoError(t, err)
			caller := verifiedCaller(t, secrets, sidecarCall{method: upstream.Method, path: upstream.URL.EscapedPath(),
				query: upstream.URL.RawQuery, header: upstream.Header, body: captured.body})
			require.Equal(t, tc.paid, caller.Accepted)
			request := maskSidecarWireValue(t, captured.head, `(?mi)^Host:[ \t]*127\.0\.0\.1:([0-9]+)[ \t]*\r$`, "<port>")
			request = maskSidecarWireValue(t, request, `(?mi)^X-Anvil-Sidecar-Request-Id:[ \t]*([0-9a-f]{32})[ \t]*\r$`, "<request ID>")
			request = maskSidecarWireValue(t, request, `(?mi)^X-Anvil-Sidecar-Timestamp:[ \t]*([0-9]+)[ \t]*\r$`, "<timestamp>")
			request = maskSidecarWireValue(t, request, `(?mi)^X-Anvil-Sidecar-Signature:[ \t]*v1=([0-9a-f]{64})[ \t]*\r$`, "<signature>")
			if tc.paid {
				request = maskSidecarWireValue(t, request, `(?mi)^X-Anvil-Sidecar-Payment-Txid:[ \t]*([0-9a-f]{64})[ \t]*\r$`, "<txid>")
				response = maskSidecarWireReceipt(t, response, caller.Txid)
			}
			if tc.scoped || tc.name == "worker-500" {
				response += responseBody
			}
			require.Equal(t, before[tc.name], sidecarWireExchange{Request: request, Response: response})
		})
	}
}

// Match the volatile value only, leaving field names, separators, order, and
// whitespace in the captured byte sequence.
func sidecarWireValue(t *testing.T, wire, pattern string) (start, end int) {
	t.Helper()
	matches := regexp.MustCompile(pattern).FindAllStringSubmatchIndex(wire, -1)
	require.Len(t, matches, 1, "pattern %s in %q", pattern, wire)
	return matches[0][2], matches[0][3]
}

func maskSidecarWireValue(t *testing.T, wire, pattern, fixed string) string {
	t.Helper()
	start, end := sidecarWireValue(t, wire, pattern)
	return wire[:start] + fixed + wire[end:]
}

func maskSidecarWireReceipt(t *testing.T, wire, txid string) string {
	t.Helper()
	start, end := sidecarWireValue(t, wire, `(?mi)^X402-Receipt:[ \t]*([a-z0-9_-]+)[ \t]*\r$`)
	encoding := base64.RawURLEncoding.Strict()
	receipt, err := encoding.DecodeString(wire[start:end])
	require.NoError(t, err)
	// Keep the original base64url and JSON layouts, including amount, timestamp,
	// field order and punctuation. Only the transaction ID changes between runs.
	txStart, txEnd := sidecarWireValue(t, string(receipt), `"txid":"([0-9a-f]{64})"`)
	require.Equal(t, txid, string(receipt[txStart:txEnd]))
	normalized := string(receipt[:txStart]) + strings.Repeat("0", 64) + string(receipt[txEnd:])
	return wire[:start] + encoding.EncodeToString([]byte(normalized)) + wire[end:]
}

func rawSidecarWireReply(t *testing.T, node *httptest.Server, req *http.Request) string {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", node.Listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	req.Close = true
	require.NoError(t, req.Write(conn))
	wire, err := io.ReadAll(conn)
	require.NoError(t, err)
	return string(wire)
}

type sidecarWireConn struct {
	net.Conn
	mu   sync.Mutex
	head string
}

func (c *sidecarWireConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	if !strings.HasSuffix(c.head, "\r\n\r\n") {
		c.head += string(p[:n])
		if i := strings.Index(c.head, "\r\n\r\n"); i >= 0 {
			c.head = c.head[:i+4]
		}
	}
	c.mu.Unlock()
	return n, err
}

type sidecarWireListener struct{ net.Listener }

func (l sidecarWireListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &sidecarWireConn{Conn: conn}, nil
}

type sidecarWireConnKey struct{}

type sidecarWireRequest struct {
	head string
	body []byte
}

func sidecarWireWorker(t *testing.T, status int) (*httptest.Server, <-chan sidecarWireRequest) {
	t.Helper()
	forwarded := make(chan sidecarWireRequest, 1)
	worker := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		conn := r.Context().Value(sidecarWireConnKey{}).(*sidecarWireConn)
		conn.mu.Lock()
		head := conn.head
		conn.mu.Unlock()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		select {
		case forwarded <- sidecarWireRequest{head: head, body: body}:
		default:
			t.Error("worker received a second forwarded request")
		}

		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Language", "en")
		w.Header().Set("ETag", `"fixture"`)
		w.Header().Set("Cache-Control", "max-age=60")
		w.Header().Add("Cache-Control", "private")
		w.Header().Set("Content-Range", "bytes 0-1/2")
		w.Header().Set("Location", "/svc/x/next")
		w.Header().Set("Set-Cookie", "sample=private")
		w.Header().Set("X-Sample", "upstream")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "reply")
	}))
	worker.Listener = sidecarWireListener{worker.Listener}
	worker.Config.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, sidecarWireConnKey{}, conn)
	}
	worker.Start()
	t.Cleanup(worker.Close)
	return worker, forwarded
}

package api

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestSidecarSSEOutlivesWriteTimeout(t *testing.T) {
	next := make(chan struct{})
	worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-next:
			_, _ = io.WriteString(w, "data: second\n\n")
		case <-r.Context().Done():
		}
	})
	reg, _ := runSidecarRegistry(t, worker.URL, func(e *sidecar.Entry) {
		e.Auth = "none"
		configureSidecarStream(t, e, `"stream":"response"`)
	})
	node := sidecarStreamNode(t, reg, 250*time.Millisecond, false)
	resp := sidecarStreamGet(t, node, "/svc/x/")
	defer resp.Body.Close()
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	lines := bufio.NewReader(resp.Body)
	line, err := lines.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: first\n", line)
	<-time.After(400 * time.Millisecond)
	close(next)
	rest, err := io.ReadAll(lines)
	require.NoError(t, err)
	require.Equal(t, "\ndata: second\n\n", string(rest))
}

func TestSidecarStreamedUploadExceedsBufferedCap(t *testing.T) {
	first := make(chan struct{})
	gotHeaders := make(chan http.Header, 1)
	worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeaders <- r.Header.Clone()
		if _, err := io.ReadFull(r.Body, make([]byte, 1)); err != nil {
			return
		}
		close(first)
		n, err := io.Copy(io.Discard, r.Body)
		if err == nil {
			_, _ = fmt.Fprintf(w, "%d", n+1)
		}
	})
	reg, _ := runSidecarRegistry(t, worker.URL, func(e *sidecar.Entry) {
		e.Auth, e.MaxBodyBytes = "none", 8<<20
		configureSidecarStream(t, e, `"stream":"response"`)
	})
	node := sidecarStreamNode(t, reg, 0, false)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	client := node.Client()
	client.Timeout = 6 * time.Second
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, node.URL+"/svc/x/", reader)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer private")
	wrote := make(chan error, 1)
	go func() {
		_, err := io.WriteString(writer, "a")
		if err == nil {
			select {
			case <-first:
				_, err = io.WriteString(writer, strings.Repeat("x", 8<<20))
			case <-req.Context().Done():
				err = req.Context().Err()
			}
		}
		wrote <- err
		_ = writer.CloseWithError(err)
	}()
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, <-wrote)
	require.Equal(t, fmt.Sprint(8<<20+1), string(body))
	headers := <-gotHeaders
	require.Empty(t, headers.Get("Authorization"))
	require.Empty(t, headers.Get(sidecar.HeaderSignature), "streaming uploads have no full-body signature")
}

var privateStreamHeaders = []string{"Authorization", "Cookie", "Set-Cookie", "X-App-Token", "X-Bsv-Payment",
	"X-Anvil-Auth", "X402-Proof", "X402-Receipt", "Payment-Signature", "Payment-Required",
	"Payment-Response", "WWW-Authenticate", "Authentication-Info", "X-Accel-Redirect", "Proxy-Authorization"}

func TestSidecarStreamAndWebSocketStripCredentials(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		name := "response"
		if upgrade {
			name = "websocket"
		}
		t.Run(name, func(t *testing.T) {
			got := make(chan http.Header, 1)
			finish := make(chan struct{})
			worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
				got <- r.Header.Clone()
				out := make(http.Header)
				for _, key := range privateStreamHeaders {
					out.Set(key, "worker-private")
				}
				out.Set("X-Sample", "worker")
				if !upgrade {
					for key, values := range out {
						w.Header()[key] = values
					}
					_, _ = io.WriteString(w, "streamed")
					_ = http.NewResponseController(w).Flush()
					select {
					case <-finish:
						_, _ = io.WriteString(w, " tail")
					case <-r.Context().Done():
					}
					return
				}
				upgrader := websocket.Upgrader{Subprotocols: []string{"echo"}}
				ws, err := upgrader.Upgrade(w, r, out)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.Close()
				typ, data, err := ws.ReadMessage()
				if err == nil {
					err = ws.WriteMessage(typ, data)
				}
				if err != nil {
					t.Error(err)
				}
			})
			reg, _ := runSidecarRegistry(t, worker.URL, func(e *sidecar.Entry) {
				e.Auth = "none"
				if upgrade {
					configureSidecarStream(t, e, `"websocket":true`)
				} else {
					configureSidecarStream(t, e, `"stream":"response"`)
				}
				e.RequestHeaders, e.ResponseHeaders = []string{"X-Sample"}, []string{"X-Sample"}
			})
			node := sidecarStreamNode(t, reg, 0, false)
			headers := make(http.Header)
			for _, key := range privateStreamHeaders {
				headers.Set(key, "caller-private")
			}
			headers.Set("X-Sample", "client")
			var response *http.Response
			if upgrade {
				dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second, Subprotocols: []string{"echo"}, EnableCompression: true}
				ws, resp, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(node.URL, "http")+"/svc/x/", headers)
				require.NoError(t, err)
				defer ws.Close()
				require.NoError(t, ws.SetReadDeadline(time.Now().Add(3*time.Second)))
				require.Equal(t, "echo", ws.Subprotocol())
				require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("echo me")))
				kind, data, err := ws.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, websocket.BinaryMessage, kind)
				require.Equal(t, "echo me", string(data))
				response = resp
			} else {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, node.URL+"/svc/x/", nil)
				require.NoError(t, err)
				req.Header = headers
				node.Client().Timeout = 3 * time.Second
				response, err = node.Client().Do(req)
				require.NoError(t, err)
				defer response.Body.Close()
				chunk := make([]byte, len("streamed"))
				_, err = io.ReadFull(response.Body, chunk)
				require.NoError(t, err)
				require.Equal(t, "streamed", string(chunk))
				close(finish)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.Equal(t, " tail", string(body))
			}
			require.Equal(t, "worker", response.Header.Get("X-Sample"))
			forwarded := <-got
			require.Equal(t, "client", forwarded.Get("X-Sample"))
			require.Empty(t, forwarded.Get("Sec-WebSocket-Extensions"))
			for _, key := range privateStreamHeaders {
				require.Empty(t, response.Header.Values(key), key)
				require.Empty(t, forwarded.Values(key), key)
			}
		})
	}
}

func TestSidecarStreamScopedFailures(t *testing.T) {
	worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Sample", "worker-private")
		if sidecar.WebSocketRequested(r) {
			http.Error(w, "worker-private", http.StatusInternalServerError)
			return
		}
		// A 200 with a promised body that never arrives fails on the first
		// read, after the upstream headers have already passed validation.
		w.Header().Set("Content-Length", "14")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
	})
	reg, _ := runSidecarRegistry(t, worker.URL, func(e *sidecar.Entry) {
		e.Auth = "none"
		configureSidecarStream(t, e, `"stream":"response","websocket":true`)
		e.ResponseHeaders = []string{"X-Sample"}
	})
	node := sidecarStreamNode(t, reg, 0, true)
	httpResponse := sidecarStreamGet(t, node, "/svc/x/")
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	_, wsResponse, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(node.URL, "http")+"/svc/x/", nil)
	require.ErrorIs(t, err, websocket.ErrBadHandshake)
	for _, response := range []*http.Response{httpResponse, wsResponse} {
		require.NotNil(t, response)
		defer response.Body.Close()
		require.Equal(t, http.StatusNotFound, response.StatusCode)
		require.Empty(t, response.Header.Get("X-Sample"))
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Equal(t, "404 page not found\n", string(body))
	}
}

func sidecarStreamWorker(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(worker.Close)
	return worker
}

func sidecarStreamNode(t *testing.T, reg *sidecar.Registry, writeTimeout time.Duration, scoped bool) *httptest.Server {
	t.Helper()
	srv := testServer(t)
	srv.SetSidecars(reg)
	if scoped {
		srv.ContentServer().SetServePolicy(content.ServeScoped, adminTxScope{})
	}
	return startSidecarStreamServer(t, srv, writeTimeout)
}

func startSidecarStreamServer(t *testing.T, srv *Server, writeTimeout time.Duration) *httptest.Server {
	t.Helper()
	node := httptest.NewUnstartedServer(srv.Handler())
	node.Config.WriteTimeout = writeTimeout
	node.Start()
	t.Cleanup(node.Close)
	return node
}

func sidecarStreamGet(t *testing.T, node *httptest.Server, path string) *http.Response {
	t.Helper()
	client := *node.Client()
	client.Timeout = 5 * time.Second
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, node.URL+path, nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	return resp
}

func configureSidecarStream(t *testing.T, e *sidecar.Entry, fields string) {
	t.Helper()
	wire, err := json.Marshal(e)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSuffix(string(wire), "}")+","+fields+"}"), e))
}

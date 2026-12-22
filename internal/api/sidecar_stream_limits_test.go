package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestSidecarStreamCutoffs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		config    string
		heartbeat bool
		change    func(*sidecar.Registry) error
	}{
		{name: "duration", config: `"max_stream_secs":1`, heartbeat: true},
		{name: "idle", config: `"max_stream_secs":10,"stream_idle_secs":1`},
		{name: "remove", config: `"max_stream_secs":10`, change: func(r *sidecar.Registry) error { return r.Remove("x") }},
		{name: "retire", config: `"max_stream_secs":10`, change: func(r *sidecar.Registry) error {
			entry, _ := r.Get("x")
			entry.Description = "new generation"
			return r.Set(entry)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closed := make(chan struct{})
			worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
				defer close(closed)
				rc := http.NewResponseController(w)
				_, _ = io.WriteString(w, "first\n")
				_ = rc.Flush()
				if !tc.heartbeat {
					<-r.Context().Done()
					return
				}
				timer := time.NewTicker(50 * time.Millisecond)
				defer timer.Stop()
				for {
					select {
					case <-timer.C:
						_, _ = io.WriteString(w, "heartbeat\n")
						if rc.Flush() != nil {
							return
						}
					case <-r.Context().Done():
						return
					}
				}
			})
			reg, _ := runSidecarRegistry(t, worker.URL, func(e *sidecar.Entry) {
				e.Auth = "none"
				configureSidecarStream(t, e, `"stream":"response",`+tc.config)
			})
			node := sidecarStreamNode(t, reg, 0, false)
			started := time.Now()
			resp := sidecarStreamGet(t, node, "/svc/x/")
			defer resp.Body.Close()
			first := make([]byte, len("first\n"))
			_, err := io.ReadFull(resp.Body, first)
			require.NoError(t, err)
			require.Equal(t, "first\n", string(first))
			if tc.change != nil {
				require.NoError(t, tc.change(reg))
			}
			rest, err := io.ReadAll(resp.Body)
			require.Error(t, err, "a prematurely terminated stream must not look complete")
			require.Less(t, time.Since(started), 4*time.Second)
			if tc.change == nil {
				require.GreaterOrEqual(t, time.Since(started), 800*time.Millisecond)
			}
			if tc.heartbeat {
				require.Contains(t, string(rest), "heartbeat\n")
			}
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream stream still open")
			}
		})
	}
}

func TestSidecarWebSocketSharesCountAndClosesOnRetirement(t *testing.T) {
	closed := make(chan struct{})
	worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
		u := websocket.Upgrader{}
		conn, err := u.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer close(closed)
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
	})
	reg, _ := runSidecarRegistry(t, worker.URL, func(e *sidecar.Entry) {
		e.Auth = "none"
		configureSidecarStream(t, e, `"websocket":true,"stream":"response","max_streams":1`)
	})
	node := sidecarStreamNode(t, reg, 0, false)
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	ws, _, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(node.URL, "http")+"/svc/x/", nil)
	require.NoError(t, err)
	defer ws.Close()
	resp := sidecarStreamGet(t, node, "/svc/x/")
	defer resp.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "ERR_SIDECAR_BUSY")
	require.NoError(t, reg.Remove("x"))
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, _, err = ws.ReadMessage()
	require.Error(t, err)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream socket still open")
	}
}

func TestSidecarStreamSettlesBeforeFirstByte(t *testing.T) {
	next := make(chan struct{})
	worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(w, r.Header.Get(sidecar.HeaderPaymentAccepted))
		_ = http.NewResponseController(w).Flush()
		select {
		case <-next:
			_, _ = io.WriteString(w, "finished")
		case <-r.Context().Done():
		}
	})
	reg, _ := runSidecarRegistry(t, worker.URL, func(e *sidecar.Entry) {
		e.Auth, e.PriceSats = "none", 7
		configureSidecarStream(t, e, `"stream":"response"`)
	})
	fix := newBRC121Fix(t, 7)
	fix.now = time.Unix(1767225600, 0)
	srv := testServer(t)
	srv.SetSidecars(reg)
	srv.paymentGate = fix.pg
	node := startSidecarStreamServer(t, srv, 0)
	client := node.Client()
	client.Timeout = 3 * time.Second
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, node.URL+"/svc/x/", nil)
	require.NoError(t, err)
	for key, value := range fix.payment(t, 8, brc121Pay{}) {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, resp.Header.Get("X402-Receipt"))
	accepted := make([]byte, len("true\n"))
	_, err = io.ReadFull(resp.Body, accepted)
	require.NoError(t, err)
	require.Equal(t, "true\n", string(accepted))
	close(next)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "finished", string(body))
}

func TestSidecarStreamEntryPreservesSignedBRC31Response(t *testing.T) {
	finish := make(chan struct{})
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) {
		configureSidecarStream(t, e, `"stream":"response","max_streams":1`)
	}, func(w http.ResponseWriter, call sidecarCall) {
		_, _ = io.WriteString(w, "served")
		if call.path == "/hold" {
			_ = http.NewResponseController(w).Flush()
			<-finish
		}
	})
	// Use the registry's forwarding entry point to fill the stream slot on
	// this service before a signed request enters through the public API.
	reg := f.srv.sidecars
	entry, ok := reg.Get("x")
	require.True(t, ok)
	holder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failure := reg.Forward(w, r, entry, sidecar.Caller{}); failure != nil {
			writeSidecarFailure(w, r, failure)
		}
	}))
	defer holder.Close()
	defer close(finish)
	resp := sidecarStreamGet(t, holder, "/svc/x/hold")
	defer resp.Body.Close()
	chunk := make([]byte, len("served"))
	_, err := io.ReadFull(resp.Body, chunk)
	require.NoError(t, err)
	require.Equal(t, "served", string(chunk))

	_, _, client := newKeyWallet(t)
	status, body, _, err := f.fetch(t, client, http.MethodGet, "/svc/x/", nil, nil)
	require.NoError(t, err, "AuthFetch verifies the full response")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "served", body)
}

func TestSidecarStreamProtectedEntriesRefuseUploadConfiguration(t *testing.T) {
	for _, entry := range []string{`"auth":"brc31"`, `"auth":"none","price_sats":10`} {
		for _, feature := range []string{`"websocket":true`, `"stream":"request"`} {
			t.Run(entry+"/"+feature, func(t *testing.T) {
				srv := testServer(t)
				srv.SetSidecars(sidecar.New(t.TempDir(), nil))
				srv.authToken = "stream-test-token"
				wire := `{"name":"x","upstream":"http://127.0.0.1:1",` + entry + "," + feature + "}"
				req := httptest.NewRequest(http.MethodPost, "/admin/sidecars", strings.NewReader(wire))
				req.Header.Set("Authorization", "Bearer "+srv.authToken)
				res := httptest.NewRecorder()
				srv.Handler().ServeHTTP(res, req)
				require.Equal(t, http.StatusBadRequest, res.Code)
				require.Equal(t, "ERR_SIDECAR_INVALID_STREAM", codeOf(t, res))
			})
		}
	}
}

func TestSidecarStreamIdleInterruptsUpload(t *testing.T) {
	started := make(chan struct{})
	finished := make(chan struct{})
	worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		var b [1]byte
		if _, err := io.ReadFull(r.Body, b[:]); err != nil {
			return
		}
		close(started)
		_, _ = io.Copy(io.Discard, r.Body)
	})
	reg, _ := runSidecarRegistry(t, worker.URL, func(e *sidecar.Entry) {
		e.Auth = "none"
		configureSidecarStream(t, e, `"stream":"response","stream_idle_secs":1`)
	})
	node := sidecarStreamNode(t, reg, 0, false)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	go func() { _, _ = io.WriteString(writer, "a") }()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, node.URL+"/svc/x/", reader)
	require.NoError(t, err)
	node.Client().Timeout = 4 * time.Second
	resp, err := node.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusGatewayTimeout, resp.StatusCode)
	select {
	case <-started:
	default:
		t.Fatal("worker never received the first upload byte")
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("worker body read stayed blocked after the idle timeout")
	}
}

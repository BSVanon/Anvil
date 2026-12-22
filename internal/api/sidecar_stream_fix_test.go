package api

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestSidecarWebSocketOriginPolicy(t *testing.T) {
	const public = "https://node.example"
	const listed = "https://app.example:8443"
	seen := make(chan string, 1)
	worker := sidecarStreamWorker(t, func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Origin")
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			_ = ws.Close()
		}
	})
	reg, _ := runSidecarRegistry(t, worker.URL, func(e *sidecar.Entry) {
		e.Auth = "none"
		configureSidecarStream(t, e, `"websocket":true`)
	})
	entry, ok := reg.Get("x")
	require.True(t, ok)
	srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.PublicURL = public })
	srv.SetSidecars(reg)
	node := startSidecarStreamServer(t, srv, 0)
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	cases := []struct {
		name    string
		origins []string
		allowed bool
	}{
		{"cross-site", []string{"https://other.example"}, false},
		{"same-origin", []string{public}, true},
		{"no-Origin", nil, true},
		{"listed-origin", []string{listed}, true},
		{"listed-host-wrong-port", []string{"https://app.example"}, false},
		{"duplicate-Origin", []string{public, public}, false},
		{"opaque-Origin", []string{"null"}, false},
		{"empty-Origin", []string{""}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() {
				select {
				case <-seen:
				default:
				}
			})
			if tc.name == "listed-origin" {
				configureSidecarStream(t, &entry, `"websocket_origins":["`+listed+`"]`)
				require.NoError(t, reg.Set(entry))
				require.Eventually(t, func() bool { return reg.Healthy("x") }, 3*time.Second, 5*time.Millisecond)
			}
			headers := make(http.Header)
			if tc.origins != nil {
				headers["Origin"] = tc.origins
			}
			ws, resp, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(node.URL, "http")+"/svc/x/", headers)
			if ws != nil {
				defer ws.Close()
			}
			if tc.allowed {
				require.NoError(t, err)
				require.Equal(t, headers.Get("Origin"), <-seen)
				return
			}
			require.ErrorIs(t, err, websocket.ErrBadHandshake)
			require.NotNil(t, resp)
			defer resp.Body.Close()
			require.Equal(t, http.StatusForbidden, resp.StatusCode)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Contains(t, string(body), "ERR_SIDECAR_WEBSOCKET")
			require.Empty(t, seen, "refused handshake reached the worker")
		})
	}
}

func TestSidecarWebSocketRefusesRepeatedSubprotocols(t *testing.T) {
	stub := newSidecarStub(t, nil)
	reg, _ := runSidecarRegistry(t, stub.server.URL, func(e *sidecar.Entry) {
		e.Auth = "none"
		configureSidecarStream(t, e, `"websocket":true`)
	})
	srv := testServer(t)
	srv.SetSidecars(reg)
	for _, lines := range [][]string{{"echo, other, echo"}, {"echo, other", "echo"}} {
		t.Run(strings.Join(lines, "/"), func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/svc/x/", nil)
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("the sample nonce")))
			req.Header.Set("Sec-WebSocket-Version", "13")
			for _, line := range lines {
				req.Header.Add("Sec-WebSocket-Protocol", line)
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			require.Equal(t, "ERR_SIDECAR_WEBSOCKET", codeOf(t, w))
			require.Empty(t, stub.recorded())
		})
	}
}

func TestSidecarPaidStreamUsesRetiredAdmissionSnapshot(t *testing.T) {
	fix, srv, original, secrets := newPublicPaymentSidecar(t, func(e *sidecar.Entry) {
		configureSidecarStream(t, e, `"stream":"response"`)
	})
	replacement := newSidecarStub(t, nil)
	entry, ok := srv.sidecars.Get("x")
	require.True(t, ok)
	fix.pg.brc121.afterClaim = func() {
		entry.Upstream = replacement.server.URL
		if err := srv.sidecars.Set(entry); err != nil {
			t.Error(err)
		}
	}
	w := serveSidecarPaymentTest(srv, "/svc/x/a", "payload", fix.payment(t, 7, brc121Pay{}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	calls := original.recorded()
	require.Len(t, calls, 1)
	require.Empty(t, replacement.recorded())
	require.Equal(t, "payload", string(calls[0].body))
	require.True(t, verifiedCaller(t, secrets, calls[0]).Accepted)
	internalized, _ := fix.wallet.recorded()
	require.Equal(t, 1, internalized)
}

func TestSidecarPaidStreamAttemptsForwardAfterPreDialEdit(t *testing.T) {
	fix, srv, original, secrets := newPublicPaymentSidecar(t, func(e *sidecar.Entry) {
		configureSidecarStream(t, e, `"stream":"response"`)
	})
	replacement := newSidecarStub(t, nil)
	entry, ok := srv.sidecars.Get("x")
	require.True(t, ok)
	req := httptest.NewRequest(http.MethodPost, "/svc/x/paid", strings.NewReader("payload"))
	for name, value := range fix.payment(t, 7, brc121Pay{}) {
		req.Header.Set(name, value)
	}
	w := &sidecarPreDialRecorder{ResponseRecorder: httptest.NewRecorder()}
	w.beforeDial = func() {
		internalized, _ := fix.wallet.recorded()
		require.Equal(t, 1, internalized)
		require.Empty(t, original.recorded())
		entry.Upstream = replacement.server.URL
		require.NoError(t, srv.sidecars.Set(entry))
	}
	srv.Handler().ServeHTTP(w, req)

	require.Nil(t, w.beforeDial, "the entry edit must run before the dial")
	calls := original.recorded()
	require.Len(t, calls, 1, "status %d: %s", w.Code, w.Body.String())
	require.Empty(t, replacement.recorded())
	require.Equal(t, "/paid", calls[0].path)
	require.Equal(t, "payload", string(calls[0].body))
	require.True(t, verifiedCaller(t, secrets, calls[0]).Accepted)
	internalized, _ := fix.wallet.recorded()
	require.Equal(t, 1, internalized)
}

type sidecarPreDialRecorder struct {
	*httptest.ResponseRecorder
	beforeDial func()
}

func (w *sidecarPreDialRecorder) SetWriteDeadline(deadline time.Time) error {
	// Forward clears the listener deadline after acquiring the stream slot.
	if deadline.IsZero() && w.beforeDial != nil {
		beforeDial := w.beforeDial
		w.beforeDial = nil
		beforeDial()
	}
	return nil
}

func TestSidecarPaidStreamClosesOnRetirementAfterDispatch(t *testing.T) {
	fix, srv, stub, _ := newPublicPaymentSidecar(t, func(e *sidecar.Entry) {
		configureSidecarStream(t, e, `"stream":"response"`)
	})
	finish := make(chan struct{})
	defer close(finish)
	stub.setReply(func(w http.ResponseWriter, _ sidecarCall) {
		_, _ = io.WriteString(w, "served")
		_ = http.NewResponseController(w).Flush()
		<-finish
	})
	node := startSidecarStreamServer(t, srv, 0)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, node.URL+"/svc/x/", nil)
	require.NoError(t, err)
	for key, value := range fix.payment(t, 7, brc121Pay{}) {
		req.Header.Set(key, value)
	}
	client := node.Client()
	client.Timeout = 3 * time.Second
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	chunk := make([]byte, len("served"))
	_, err = io.ReadFull(resp.Body, chunk)
	require.NoError(t, err)
	require.Equal(t, "served", string(chunk))

	require.NoError(t, srv.sidecars.Remove("x"))
	_, err = io.ReadAll(resp.Body)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Len(t, stub.recorded(), 1)
	internalized, _ := fix.wallet.recorded()
	require.Equal(t, 1, internalized)
}

func TestSidecarPaidStreamAttemptsForwardIfSlotsFillDuringSettlement(t *testing.T) {
	fix, srv, stub, _ := newPublicPaymentSidecar(t, func(e *sidecar.Entry) {
		configureSidecarStream(t, e, `"stream":"response","max_streams":1`)
	})
	finish := make(chan struct{})
	stub.setReply(func(w http.ResponseWriter, call sidecarCall) {
		_, _ = io.WriteString(w, "served")
		if call.path == "/hold" {
			_ = http.NewResponseController(w).Flush()
			<-finish
		}
	})
	reg := srv.sidecars
	entry, ok := reg.Get("x")
	require.True(t, ok)
	holder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failure := reg.Forward(w, r, entry, sidecar.Caller{}); failure != nil {
			writeSidecarFailure(w, r, failure)
		}
	}))
	defer holder.Close()
	defer close(finish)
	var held *http.Response
	fix.pg.brc121.afterClaim = func() {
		held = sidecarStreamGet(t, holder, "/svc/x/hold")
		require.Equal(t, http.StatusOK, held.StatusCode)
	}
	defer func() {
		if held != nil {
			_ = held.Body.Close()
		}
	}()

	w := serveSidecarPaymentTest(srv, "/svc/x/paid", "payload", fix.payment(t, 7, brc121Pay{}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "served", w.Body.String())
	require.Equal(t, "6", w.Header().Get("Content-Length"), "the admitted paid attempt was buffered")
	calls := stub.recorded()
	require.Len(t, calls, 2)
	require.Equal(t, "/paid", calls[1].path)
	require.Equal(t, "true", calls[1].header.Get(sidecar.HeaderPaymentAccepted))
	internalized, _ := fix.wallet.recorded()
	require.Equal(t, 1, internalized)
}

func TestSidecarStreamConfigRejectsOversizedProtectedUploads(t *testing.T) {
	t.Run("priced unknown length", func(t *testing.T) {
		fix, srv, stub, _ := newPublicPaymentSidecar(t, func(e *sidecar.Entry) {
			configureSidecarStream(t, e, `"stream":"response"`)
			e.MaxBodyBytes = 4
		})
		req := httptest.NewRequest(http.MethodPost, "/svc/x/a", strings.NewReader("12345"))
		req.ContentLength = -1
		for key, value := range fix.payment(t, 7, brc121Pay{}) {
			req.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
		require.Equal(t, "ERR_SIDECAR_BODY_TOO_LARGE", codeOf(t, w))
		require.Empty(t, w.Header().Get(HeaderX402Receipt))
		require.Empty(t, stub.recorded())
		internalized, _ := fix.wallet.recorded()
		require.Zero(t, internalized)
	})
	t.Run("BRC-31 entry", func(t *testing.T) {
		f := newPaidSidecarFixture(t, func(e *sidecar.Entry) {
			configureSidecarStream(t, e, `"stream":"response"`)
			e.MaxBodyBytes, e.PriceSats = 1000, 7
		}, nil)
		req := httptest.NewRequest(http.MethodPost, "https://storage.invalid/svc/x/a", strings.NewReader(strings.Repeat("a", 5000)))
		setUnsignedBRC31Headers(req)
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
		require.Empty(t, w.Header().Get(HeaderX402Receipt))
		require.Empty(t, f.stub.recorded())
		require.Empty(t, f.wallet.internalized())
	})
}

func TestSidecarStateDropsNewlyProhibitedHeaders(t *testing.T) {
	stub := newSidecarStub(t, func(w http.ResponseWriter, _ sidecarCall) {
		w.Header().Set("X-Accel-Redirect", "/private")
		w.Header().Set("X-Allowed", "worker")
		_, _ = io.WriteString(w, "served")
	})
	dir := t.TempDir()
	writer := sidecar.New(dir, nil)
	for _, name := range []string{"x", "other"} {
		entry := sidecar.DefaultEntry(name, stub.server.URL)
		entry.Auth = "none"
		require.NoError(t, writer.Add(entry))
	}
	editSidecarStateFile(t, dir, "x", "request_headers", `["payment-signature","X-Allowed"]`)
	editSidecarStateFile(t, dir, "x", "response_headers", `["X-Accel-Redirect","X-Allowed"]`)
	reg := sidecar.New(dir, nil)
	require.NoError(t, reg.Load())
	startSidecarRegistry(t, reg)
	require.Eventually(t, func() bool { return reg.Healthy("other") }, 3*time.Second, 5*time.Millisecond)

	srv := testServer(t)
	srv.SetSidecars(reg)
	srv.authToken = "sidecar-doctor-token"
	for _, name := range []string{"other", "x"} {
		req := httptest.NewRequest(http.MethodGet, "/svc/"+name+"/", nil)
		req.Header.Set("Payment-Signature", "client-private")
		req.Header.Set("X-Allowed", "client")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, "served", w.Body.String())
		require.Empty(t, w.Header().Get("X-Accel-Redirect"))
		if name == "x" {
			require.Equal(t, "worker", w.Header().Get("X-Allowed"))
		}
	}
	calls := stub.recorded()
	require.Len(t, calls, 2)
	require.Equal(t, "client", calls[1].header.Get("X-Allowed"))
	require.Empty(t, calls[1].header.Get("Payment-Signature"))

	req := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
	req.Header.Set("Authorization", "Bearer "+srv.authToken)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Regexp(t, `"id":"sidecar\.x","status":"`+string(doctor.StatusWarn)+`"[^}]*"dropped_headers":\["Payment-Signature","X-Accel-Redirect"\]`, w.Body.String())

	bad := httptest.NewRequest(http.MethodPut, "/admin/sidecars/x", strings.NewReader(
		`{"name":"x","upstream":"`+stub.server.URL+`","request_headers":["payment-signature"]}`))
	bad.Header.Set("Authorization", "Bearer "+srv.authToken)
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, bad)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Equal(t, "ERR_SIDECAR_INVALID_HEADERS", codeOf(t, w))
}

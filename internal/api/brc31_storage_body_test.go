package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestOrdinarySignedPostsReuseHTTP1Connection(t *testing.T) {
	t.Run("messagebox", func(t *testing.T) {
		_, server, _ := testServerBRC31(t)
		_, recipient, _ := newKeyWallet(t)
		_, _, caller := newKeyWallet(t)
		body := `{"recipient":"` + recipient + `","messageBox":"test","body":"message"}`
		assertSignedPostReuse(t, server, caller, "/sendMessage", body, false)
	})
	t.Run("header-paid upload", func(t *testing.T) {
		f := newPaidStorageFixture(t, paidStorageRate)
		server := httptest.NewServer(f.srv.Handler())
		t.Cleanup(server.Close)
		assertSignedPostReuse(t, server, payingClient(t, brc105BuiltValid), "/upload", `{"fileSize":4,"retentionPeriod":60}`, true)
		require.Len(t, f.wallet.internalized(), 2)
	})
}

func TestStorageMultipartReadPressureIsRetryable(t *testing.T) {
	for _, length := range []string{"declared", "chunked"} {
		for _, phase := range []string{"before wait", "after wait", "read timeout"} {
			t.Run(length+"/"+phase, func(t *testing.T) {
				const boundary = "pressured-storage"
				wire := multipartPaymentWire(boundary, strings.Repeat("x", int(maxBRC31DefaultBody)), "application/json", "{}")
				guard := routeguard.New(32<<20, 1, 1, 20*time.Millisecond)
				sessions := newBRC31SessionManager(time.Hour, defaultBRC31MaxSessions)
				t.Cleanup(sessions.Close)
				srv := &Server{
					brc31BodyGuard: guard, brc31Sessions: sessions,
					brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: 5 * time.Second,
				}
				handler := srv.boundBRC31Body(brc31TestMux("POST /upload"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNoContent)
				}))
				session := &auth.PeerSession{
					SessionNonce: "pressured", PeerIdentityKey: brc31WaitTestIdentity,
					IsAuthenticated: phase == "read timeout",
				}
				require.NoError(t, sessions.AddSession(session))
				req := brc31WaitTestRequest("/upload", session.SessionNonce, "198.51.100.1:1234")
				req.Body, req.ContentLength = io.NopCloser(strings.NewReader(wire)), int64(len(wire))
				req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
				if length == "chunked" {
					req.ContentLength = -1
				}
				exhaust := func() {
					t.Helper()
					for range routeguard.ClientReadPermits {
						ticket, err := guard.Begin(httptest.NewRecorder(), req, false)
						require.NoError(t, err)
						t.Cleanup(ticket.Close)
					}
				}
				if phase == "read timeout" {
					req.Body = io.NopCloser(storageTimedOutReader{})
					result := runBRC31WaitRequest(handler, req)
					require.Equal(t, http.StatusRequestTimeout, result.response.Code, result.response.Body.String())
					return
				}
				if phase == "before wait" {
					exhaust()
				}
				done := make(chan brc31WaitResult, 1)
				go func() { done <- runBRC31WaitRequest(handler, req) }()
				if phase == "after wait" || length == "chunked" {
					// Chunked requests always park before they take a permit.
					waitForBRC31WaitCount(t, srv.brc31Waits, 1)
					require.Zero(t, guard.Reserved())
					if phase == "after wait" {
						exhaust()
					}
					session.IsAuthenticated = true
					sessions.UpdateSession(session)
				}
				result := <-done
				require.Equal(t, http.StatusServiceUnavailable, result.response.Code, result.response.Body.String())
				require.NotEmpty(t, result.response.Header().Get("Retry-After"))
				require.Zero(t, guard.Reserved())
			})
		}
	}
}

type storageTimedOutReader struct{}

func (storageTimedOutReader) Read([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

func TestStorageMultipartCertificateWaitPressureIsRetryable(t *testing.T) {
	const boundary = "wait-capacity"
	const contentType = "multipart/form-data; boundary=" + boundary
	base := multipartPaymentWire(boundary, "{}", "application/json", "{}")
	large := multipartPaymentWire(boundary, strings.Repeat(" ", int(maxBRC31DefaultBody))+"{}", "application/json", "{}")
	guard := routeguard.New(100<<20, 1, 1, 20*time.Millisecond)
	sessions := newBRC31SessionManager(time.Hour, defaultBRC31MaxSessions)
	t.Cleanup(sessions.Close)
	srv := &Server{
		brc31BodyGuard: guard, brc31Sessions: sessions,
		brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: time.Second,
	}
	addBRC31WaitTestSession(t, sessions, "pending", false)
	handler := srv.boundBRC31Body(brc31TestMux("POST /upload", "POST /renew", "POST /listMessages"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request reached the handler despite a full certificate wait pool")
	}))
	const remote = "198.51.100.1:1234"
	for range brc31CertificateWaitsPerClient {
		release, ok := srv.brc31Waits.acquire(brc31WaitTestRequest("/upload", "pending", remote))
		require.True(t, ok)
		t.Cleanup(release)
	}
	for _, tc := range []struct {
		name, path, wire, retryAfter string
		chunked                      bool
	}{
		{"small declared", "/upload", base, strconv.Itoa(routeguard.RetryAfterSeconds), false},
		{"large declared", "/renew", large, strconv.Itoa(routeguard.RetryAfterSeconds), false},
		{"chunked", "/upload", large, strconv.Itoa(routeguard.RetryAfterSeconds), true},
		{"other route", "/listMessages", base, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := brc31WaitTestRequest(tc.path, "pending", remote)
			req.Body, req.ContentLength = io.NopCloser(strings.NewReader(tc.wire)), int64(len(tc.wire))
			req.Header.Set("Content-Type", contentType)
			if tc.chunked {
				req.ContentLength = -1
			}
			result := runBRC31WaitRequest(handler, req)
			assertAuthCapacity(t, result)
			require.Equal(t, tc.retryAfter, result.response.Header().Get("Retry-After"))
			require.Zero(t, guard.Reserved())
		})
	}
}

func TestSmallStorageMultipartReservesParseWeight(t *testing.T) {
	const boundary = "small-storage"
	const contentType = "multipart/form-data; boundary=" + boundary
	const size = 65536
	empty := multipartPaymentWire(boundary, "", "application/json", "{}")
	full := multipartPaymentWire(boundary, strings.Repeat(" ", size-len(empty)), "application/json", "{}")
	route := brc31JSONRoute(size).route
	ordinaryWeight, _ := route.Reservation(size)
	route.BEEFParse = true
	parseWeight, _ := route.Reservation(size)
	require.Greater(t, parseWeight, ordinaryWeight)

	for _, tc := range []struct {
		name, wire string
		length     int64
		want       int64
	}{
		{"declared", full, size, parseWeight},
		{"chunked", full, -1, parseWeight},
		{"declared nonmatch", "x" + full[1:], size, ordinaryWeight},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := routeguard.New(100<<20, 1, 1, 20*time.Millisecond)
			srv := &Server{brc31BodyGuard: guard}
			handler := srv.boundBRC31Body(brc31TestMux("POST /upload"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, tc.want, guard.Reserved())
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, tc.wire, string(body))
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(tc.wire))
			req.ContentLength = tc.length
			req.Header.Set(brc104.HeaderVersion, auth.AUTH_VERSION)
			req.Header.Set("Content-Type", contentType)
			result := runBRC31WaitRequest(handler, req)
			require.Equal(t, http.StatusNoContent, result.response.Code, result.response.Body.String())
			require.Zero(t, guard.Reserved())
		})
	}
}

func TestStorageMultipartWireLimit(t *testing.T) {
	const boundary = "wire-limit"
	const contentType = "multipart/form-data; boundary=" + boundary
	header := "--" + boundary + "\r\n" + brc105PaymentPart
	wire := header + strings.Repeat("x", maxBRC105MultipartBodyBytes-len(header))
	srv := &Server{}
	handler := srv.boundBRC31Body(brc31TestMux("POST /upload", "POST /renew", "POST /listMessages"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, path := range []string{"/upload", "/renew", "/listMessages"} {
		for _, chunked := range []bool{false, true} {
			send := func(body string, status int) {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Content-Type", contentType)
				req.Header.Set("X-BSV-Auth-Version", "0.1")
				if chunked {
					req.ContentLength = -1
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				require.Equal(t, status, w.Code, w.Body.String())
			}
			if path == "/listMessages" {
				send(wire, http.StatusRequestEntityTooLarge)
				continue
			}
			send(wire, http.StatusNoContent)
			send(wire+"x", http.StatusRequestEntityTooLarge)
			send("x"+wire[1:], http.StatusRequestEntityTooLarge)
		}
	}
}

func assertSignedPostReuse(t *testing.T, server *httptest.Server, caller wallet.Interface, path, body string, paid bool) {
	t.Helper()
	connections := make(chan httptrace.GotConnInfo, 8)
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == path && r.Header.Get(brc104.HeaderSignature) != "" && (!paid || r.Header.Get(HeaderBSVPayment) != "") {
			trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { connections <- info }}
			r = r.WithContext(httptrace.WithClientTrace(r.Context(), trace))
		}
		resp, err := server.Client().Transport.RoundTrip(r)
		if err == nil && resp.ProtoMajor != 1 {
			t.Errorf("expected HTTP/1.x, got %s", resp.Proto)
		}
		return resp, err
	})
	client := authhttp.New(caller, authhttp.WithHttpClient(&http.Client{Transport: transport}), authhttp.WithoutLogging())
	for range 2 {
		resp, err := client.Fetch(t.Context(), server.URL+path, &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: []byte(body),
		})
		require.NoError(t, err)
		reply, err := readStorageResult(resp)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, reply.status, reply.body)
	}
	require.Len(t, connections, 2, "both authenticated dispatches must be traced")
	first, second := <-connections, <-connections
	require.True(t, second.Reused, "the second signed POST opened a new connection")
	require.Equal(t, first.Conn, second.Conn)
}

type countedStorageForm struct {
	io.Reader
	read atomic.Int64
}

func (body *countedStorageForm) Read(p []byte) (int, error) {
	n, err := body.Reader.Read(p)
	body.read.Add(int64(n))
	return n, err
}

func TestBRC31ParkedStorageFormsHoldNoRouteGuardReservation(t *testing.T) {
	const boundary = "parked-storage"
	const contentType = "multipart/form-data; boundary=" + boundary
	prefix := "--" + boundary + "\r\n" + brc105PaymentPart
	wire := multipartPaymentWire(boundary, strings.Repeat("x", int(maxBRC31DefaultBody)), "application/json", "{}")
	for _, path := range []string{"/upload", "/renew"} {
		t.Run(path, func(t *testing.T) {
			guard := routeguard.New(32<<20, 1, 1, 20*time.Millisecond)
			sessions := newBRC31SessionManager(time.Hour, defaultBRC31MaxSessions)
			t.Cleanup(sessions.Close)
			srv := &Server{
				brc31BodyGuard: guard, brc31Sessions: sessions,
				brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: 5 * time.Second,
			}
			handler := srv.boundBRC31Body(brc31TestMux("POST "+path, "POST /sendMessage"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/sendMessage" {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				if body, err := io.ReadAll(r.Body); err != nil || string(body) != wire {
					http.Error(w, "resumed form differs from the wire body", http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))

			session := &auth.PeerSession{SessionNonce: "parked-storage", PeerIdentityKey: brc31WaitTestIdentity}
			require.NoError(t, sessions.AddSession(session))
			body := &countedStorageForm{Reader: strings.NewReader(wire)}
			req := brc31WaitTestRequest(path, session.SessionNonce, "198.51.100.1:1234")
			req.Body, req.ContentLength = io.NopCloser(body), int64(len(wire))
			req.Header.Set("Content-Type", contentType)
			done := make(chan brc31WaitResult, 1)
			go func() { done <- runBRC31WaitRequest(handler, req) }()

			waitForBRC31WaitCount(t, srv.brc31Waits, 1)
			require.Zero(t, guard.Reserved())
			require.EqualValues(t, len(prefix), body.read.Load())

			addBRC31WaitTestSession(t, sessions, "honest", true)
			honest := runBRC31WaitRequest(handler, brc31WaitTestRequest("/sendMessage", "honest", req.RemoteAddr))
			require.Equal(t, http.StatusAccepted, honest.response.Code)

			session.IsAuthenticated = true
			sessions.UpdateSession(session)
			result := <-done
			require.Equal(t, http.StatusNoContent, result.response.Code, result.response.Body.String())
			require.EqualValues(t, len(wire), body.read.Load())
			require.Zero(t, guard.Reserved())
		})
	}
}

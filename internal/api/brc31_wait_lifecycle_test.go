package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func (r *brc31CountingReader) Close() error { return nil }

func brc31LifecycleNonce(fill byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, 32))
}

func brc31PendingRequest(ctx context.Context, identity *ec.PublicKey, nonce, messageNonce string) *http.Request {
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/listMessages", http.NoBody)
	request.Body = &brc31CountingReader{remaining: 2}
	request.ContentLength = 2
	request.RemoteAddr = "198.51.100.1:1234"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(brc104.HeaderVersion, auth.AUTH_VERSION)
	request.Header.Set(brc104.HeaderIdentityKey, hex.EncodeToString(identity.Compressed()))
	request.Header.Set(brc104.HeaderMessageType, string(auth.MessageTypeGeneral))
	request.Header.Set(brc104.HeaderNonce, messageNonce)
	request.Header.Set(brc104.HeaderYourNonce, nonce)
	request.Header.Set(brc104.HeaderSignature, "00")
	request.Header.Set(brc104.HeaderRequestID, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	return request
}

func brc31CertificateWaitMiddleware(t *testing.T, nodeWallet wallet.Interface, manager auth.SessionManager, timeout time.Duration) http.Handler {
	t.Helper()
	return middleware.NewAuth(nodeWallet,
		middleware.WithAuthSessionManager(manager),
		middleware.WithAuthCertificatesToRequest(brc31TestCertificateRequest(t)),
		middleware.WithAuthCertificatesReceivedListener(func(context.Context, *ec.PublicKey, []*certificates.VerifiableCertificate) error { return nil }),
		middleware.WithAuthCertificateWaitTimeout(timeout),
	).HTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("certificate-pending request reached the protected handler")
	}))
}

func TestBRC31CertificateTimeoutMatchesMiddleware(t *testing.T) {
	for _, accept := range []string{"", "text/plain"} {
		t.Run("accept="+accept, func(t *testing.T) {
			testBRC31CertificateTimeoutMatchesMiddleware(t, accept)
		})
	}
}

func testBRC31CertificateTimeoutMatchesMiddleware(t *testing.T, accept string) {
	clientKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	const timeout = 20 * time.Millisecond
	_, _, nodeWallet := newKeyWallet(t)
	nonce, err := utils.CreateNonce(t.Context(), nodeWallet, wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	if err != nil {
		t.Fatal(err)
	}

	controlManager := auth.NewSessionManager()
	if err := controlManager.AddSession(&auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: clientKey.PubKey()}); err != nil {
		t.Fatal(err)
	}
	control := httptest.NewRecorder()
	controlRequest := brc31PendingRequest(t.Context(), clientKey.PubKey(), nonce, brc31LifecycleNonce(2))
	if accept != "" {
		controlRequest.Header.Set("Accept", accept)
	}
	brc31CertificateWaitMiddleware(t, nodeWallet, controlManager, timeout).ServeHTTP(control, controlRequest)

	manager := newBRC31SessionManager(time.Hour, 10)
	t.Cleanup(manager.Close)
	if err := manager.AddSession(&auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: clientKey.PubKey()}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		brc31Sessions:    manager,
		brc31Waits:       newBRC31WaitAdmission(false, 1),
		brc31WaitTimeout: timeout,
	}
	actual := httptest.NewRecorder()
	actualRequest := brc31PendingRequest(t.Context(), clientKey.PubKey(), nonce, brc31LifecycleNonce(3))
	if accept != "" {
		actualRequest.Header.Set("Accept", accept)
	}
	actualBody := actualRequest.Body.(*brc31CountingReader)
	srv.boundBRC31Body(brc31TestMux("POST /listMessages"), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("timed-out request continued to the middleware")
	})).ServeHTTP(actual, actualRequest)

	if actual.Code != control.Code || actual.Body.String() != control.Body.String() {
		t.Fatalf("pre-body timeout = %d %q, middleware = %d %q", actual.Code, actual.Body.String(), control.Code, control.Body.String())
	}
	if actualBody.read.Load() != 0 {
		t.Fatalf("pre-body timeout read %d request bytes, want zero", actualBody.read.Load())
	}
	for _, header := range []string{"Content-Type", "X-Content-Type-Options"} {
		if actual.Header().Get(header) != control.Header().Get(header) {
			t.Errorf("%s = %q, middleware %q", header, actual.Header().Get(header), control.Header().Get(header))
		}
	}
}

func TestBRC31ClientDisconnectReturnsWaitPoolPlace(t *testing.T) {
	clientKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	manager := newBRC31SessionManager(time.Hour, 10)
	t.Cleanup(manager.Close)
	nonce := brc31LifecycleNonce(4)
	if err := manager.AddSession(&auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: clientKey.PubKey()}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{brc31Sessions: manager, brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: time.Second}
	ctx, cancel := context.WithCancel(t.Context())
	request := brc31PendingRequest(ctx, clientKey.PubKey(), nonce, brc31LifecycleNonce(5))
	body := request.Body.(*brc31CountingReader)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		srv.boundBRC31Body(brc31TestMux("POST /listMessages"), http.NotFoundHandler()).ServeHTTP(response, request)
		done <- response
	}()
	waitForBRC31WaitCount(t, srv.brc31Waits, 1)
	cancel()
	select {
	case response := <-done:
		if response.Body.Len() != 0 {
			t.Fatalf("disconnect wrote a response body %q", response.Body.String())
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("disconnect did not release the parked request")
	}
	if got := srv.brc31Waits.inUse(); got != 0 {
		t.Fatalf("wait-pool places after disconnect = %d, want zero", got)
	}
	if body.read.Load() != 0 {
		t.Fatalf("disconnecting parked request read %d body bytes, want zero", body.read.Load())
	}
}

func TestBRC31RemovedPendingSessionContinuesToMiddleware(t *testing.T) {
	clientKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	_, _, nodeWallet := newKeyWallet(t)
	nonce, err := utils.CreateNonce(t.Context(), nodeWallet, wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	if err != nil {
		t.Fatal(err)
	}
	manager := newBRC31SessionManager(time.Hour, 10)
	t.Cleanup(manager.Close)
	session := &auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: clientKey.PubKey()}
	if err := manager.AddSession(session); err != nil {
		t.Fatal(err)
	}
	middlewareHandler := brc31CertificateWaitMiddleware(t, nodeWallet, manager, time.Second)
	srv := &Server{brc31Sessions: manager, brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: time.Second}
	handler := srv.boundBRC31Body(brc31TestMux("POST /listMessages"), middlewareHandler)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, brc31PendingRequest(t.Context(), clientKey.PubKey(), nonce, brc31LifecycleNonce(7)))
		done <- response
	}()
	waitForBRC31WaitCount(t, srv.brc31Waits, 1)
	manager.RemoveSession(session)

	var actual *httptest.ResponseRecorder
	select {
	case actual = <-done:
	case <-time.After(time.Second):
		t.Fatal("request did not resume after its pending session was removed")
	}
	referenceManager := auth.NewSessionManager()
	reference := httptest.NewRecorder()
	brc31CertificateWaitMiddleware(t, nodeWallet, referenceManager, time.Second).ServeHTTP(
		reference, brc31PendingRequest(t.Context(), clientKey.PubKey(), nonce, brc31LifecycleNonce(8)))
	if actual.Code != reference.Code || actual.Body.String() != reference.Body.String() {
		t.Fatalf("removed-session response = %d %q, ordinary middleware = %d %q", actual.Code, actual.Body.String(), reference.Code, reference.Body.String())
	}
	if got := srv.brc31Waits.inUse(); got != 0 {
		t.Fatalf("wait-pool places after removal = %d, want zero", got)
	}
}

// TestBRC31WaiterWaitsAgainWhenSessionReturnsToPending parks a request on a
// pending session that is then authenticated and returns to pending. The
// manager steps are the ones UpdateSession takes for each change, made under
// one hold of its lock so the waiter sees only the result: the session is
// pending again, with a new change signal. The waiter must wait on that
// signal, not continue as if authenticated.
func TestBRC31WaiterWaitsAgainWhenSessionReturnsToPending(t *testing.T) {
	for _, authenticateAgain := range []bool{false, true} {
		name := "times out while pending"
		if authenticateAgain {
			name = "continues once authenticated again"
		}
		t.Run(name, func(t *testing.T) {
			owner, _ := ec.NewPrivateKey()
			manager := newBRC31SessionManager(time.Hour, 10)
			t.Cleanup(manager.Close)
			nonce := brc31LifecycleNonce(71)
			session := &auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: owner.PubKey()}
			if err := manager.AddSession(session); err != nil {
				t.Fatal(err)
			}
			timeout := 300 * time.Millisecond
			if authenticateAgain {
				timeout = 5 * time.Second
			}
			srv := &Server{brc31Sessions: manager, brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: timeout}
			request := brc31PendingRequest(t.Context(), owner.PubKey(), nonce, brc31LifecycleNonce(72))
			body := request.Body.(*brc31CountingReader)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				response := httptest.NewRecorder()
				srv.boundBRC31Body(brc31TestMux("POST /listMessages"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusNoContent)
				})).ServeHTTP(response, request)
				done <- response
			}()
			waitForBRC31WaitCount(t, srv.brc31Waits, 1)

			manager.mu.Lock()
			entry := manager.sessions[nonce]
			manager.deletePendingLocked(entry) // authenticated: the waiter's signal closes
			manager.addPendingLocked(entry)    // pending again: a new signal
			manager.mu.Unlock()

			if authenticateAgain {
				session.IsAuthenticated = true
				manager.UpdateSession(session)
			}
			var response *httptest.ResponseRecorder
			select {
			case response = <-done:
			case <-time.After(timeout + 2*time.Second):
				t.Fatal("parked request did not finish")
			}
			if authenticateAgain {
				if response.Code != http.StatusNoContent || body.read.Load() != 2 {
					t.Fatalf("re-authenticated request = %d, body reads %d; want 204 and 2", response.Code, body.read.Load())
				}
				return
			}
			if response.Code != http.StatusRequestTimeout || body.read.Load() != 0 {
				t.Fatalf("request on a session pending again = %d %q, body reads %d; want 408 and no body read",
					response.Code, response.Body.String(), body.read.Load())
			}
		})
	}
}

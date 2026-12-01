package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/testcertificates"
)

func assertBRC31IdentityMismatch(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("mismatch status = %d, want 401: %s", response.Code, response.Body.String())
	}
	if got := response.Body.String(); got != `{"status":"error","code":"ERR_AUTH_FAILED","description":"Authentication failed"}` {
		t.Fatalf("mismatch body = %q", got)
	}
	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("mismatch content type = %q, want application/json", got)
	}
}

func TestBRC31PendingSessionIdentityMismatchIsImmediate(t *testing.T) {
	owner, _ := ec.NewPrivateKey()
	other, _ := ec.NewPrivateKey()
	manager := newBRC31SessionManager(time.Hour, 100)
	t.Cleanup(manager.Close)
	nonce := brc31LifecycleNonce(31)
	session := &auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: owner.PubKey()}
	if err := manager.AddSession(session); err != nil {
		t.Fatal(err)
	}
	srv := &Server{brc31Sessions: manager, brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: time.Second}
	var reached atomic.Bool
	handler := srv.boundBRC31Body(brc31TestMux("POST /listMessages"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	request := brc31PendingRequest(t.Context(), other.PubKey(), nonce, brc31LifecycleNonce(32))
	body := request.Body.(*brc31CountingReader)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		done <- response
	}()
	select {
	case response := <-done:
		assertBRC31IdentityMismatch(t, response)
	case <-time.After(250 * time.Millisecond):
		session.IsAuthenticated = true
		manager.UpdateSession(session)
		<-done
		t.Fatal("mismatched pending request entered the certificate wait")
	}
	if srv.brc31Waits.inUse() != 0 || body.read.Load() != 0 || reached.Load() {
		t.Fatalf("mismatch used wait/body/next = %d/%d/%v, want 0/0/false", srv.brc31Waits.inUse(), body.read.Load(), reached.Load())
	}
}

func TestBRC31AuthenticatedSessionIdentityMismatchIsPreBody(t *testing.T) {
	owner, _ := ec.NewPrivateKey()
	other, _ := ec.NewPrivateKey()
	manager := newBRC31SessionManager(time.Hour, 100)
	t.Cleanup(manager.Close)
	nonce := brc31LifecycleNonce(33)
	if err := manager.AddSession(&auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: owner.PubKey(), IsAuthenticated: true}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{brc31Sessions: manager, brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: time.Second}
	var reached atomic.Bool
	request := brc31PendingRequest(t.Context(), other.PubKey(), nonce, brc31LifecycleNonce(34))
	request.Header.Set("Accept", "text/plain")
	body := request.Body.(*brc31CountingReader)
	response := httptest.NewRecorder()
	srv.boundBRC31Body(brc31TestMux("POST /listMessages"), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached.Store(true)
	})).ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || response.Body.String() != "Authentication failed" {
		t.Fatalf("plain mismatch = %d %q", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Content-Type"); got != "text/plain" {
		t.Fatalf("plain mismatch content type = %q", got)
	}
	if srv.brc31Waits.inUse() != 0 || body.read.Load() != 0 || reached.Load() {
		t.Fatalf("mismatch used wait/body/next = %d/%d/%v, want 0/0/false", srv.brc31Waits.inUse(), body.read.Load(), reached.Load())
	}
}

func TestBRC31MatchingPendingIdentityStillContinues(t *testing.T) {
	owner, _ := ec.NewPrivateKey()
	manager := newBRC31SessionManager(time.Hour, 100)
	t.Cleanup(manager.Close)
	nonce := brc31LifecycleNonce(35)
	session := &auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: owner.PubKey()}
	if err := manager.AddSession(session); err != nil {
		t.Fatal(err)
	}
	srv := &Server{brc31Sessions: manager, brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: time.Second}
	done := make(chan *httptest.ResponseRecorder, 1)
	request := brc31PendingRequest(t.Context(), owner.PubKey(), nonce, brc31LifecycleNonce(36))
	body := request.Body.(*brc31CountingReader)
	go func() {
		response := httptest.NewRecorder()
		srv.boundBRC31Body(brc31TestMux("POST /listMessages"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})).ServeHTTP(response, request)
		done <- response
	}()
	waitForBRC31WaitCount(t, srv.brc31Waits, 1)
	session.IsAuthenticated = true
	manager.UpdateSession(session)
	response := <-done
	if response.Code != http.StatusNoContent || body.read.Load() != 2 {
		t.Fatalf("matching request = status %d, body reads %d; want 204 and 2", response.Code, body.read.Load())
	}
}

func TestBRC31MismatchedCertificateResponseCannotAuthenticateNamedSession(t *testing.T) {
	srv, certifier := brc31MassCertificateServer(t)
	owner, _ := ec.NewPrivateKey()
	other, _ := ec.NewPrivateKey()
	baseWallet, err := wallet.NewCompletedProtoWallet(other)
	if err != nil {
		t.Fatal(err)
	}
	certificateWallet := wallet.NewTestWallet(t, other)
	testcertificates.NewManager(t, certificateWallet).CertificateForTest().
		WithType(brc31MassCertificateType).WithFieldValue("role", "member").IssueWithCertifier(certifier)
	clientWallet := certificateClientWallet{Interface: baseWallet, certificates: certificateWallet}
	serverIdentity, err := srv.nodeWallet.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	serverNonce, err := utils.CreateNonce(t.Context(), srv.nodeWallet, wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	if err != nil {
		t.Fatal(err)
	}
	named := &auth.PeerSession{SessionNonce: serverNonce, PeerIdentityKey: owner.PubKey()}
	if err := srv.brc31Sessions.AddSession(named); err != nil {
		t.Fatal(err)
	}
	clientSessions := auth.NewSessionManager()
	if err := clientSessions.AddSession(&auth.PeerSession{
		SessionNonce: brc31LifecycleNonce(37), PeerNonce: serverNonce,
		PeerIdentityKey: serverIdentity.PublicKey, IsAuthenticated: true,
	}); err != nil {
		t.Fatal(err)
	}
	transport := newCertificateHTTPTransport(t, newPipeHTTPClient(t, srv.Handler()))
	peer := auth.NewPeer(&auth.PeerOptions{Wallet: clientWallet, Transport: transport, SessionManager: clientSessions})
	// Name the certifier so the response carries the issued certificate; a
	// response with none is refused for its signature before the SDK reaches
	// the step that authenticates the named session.
	requested := brc31TestCertificateRequest(t)
	requested.Certifiers = []*ec.PublicKey{certifier.PubKey()}
	certificates, err := utils.GetVerifiableCertificates(context.Background(), &utils.GetVerifiableCertificatesOptions{
		Wallet: clientWallet, RequestedCertificates: requested, VerifierIdentityKey: serverIdentity.PublicKey,
	})
	if err != nil || len(certificates) == 0 {
		t.Fatalf("client certificates = %d, %v; want the issued one", len(certificates), err)
	}
	if err := peer.SendCertificateResponse(t.Context(), serverIdentity.PublicKey, certificates); err == nil {
		t.Fatal("mismatched certificate response was accepted")
	}
	stored, err := srv.brc31Sessions.GetSession(serverNonce)
	if err != nil {
		t.Fatal(err)
	}
	if stored.IsAuthenticated {
		t.Fatal("mismatched certificate response authenticated another identity's session")
	}
}

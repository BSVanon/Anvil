package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth"
	authcert "github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/testcertificates"
)

func TestRealisticCertificateHandshakeBodySize(t *testing.T) {
	if maxBRC31HandshakeBody != 64<<10 {
		t.Fatalf("handshake cap = %d, want 65536", maxBRC31HandshakeBody)
	}
	identity, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	certifier, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	certificateWallet := wallet.NewTestWallet(t, identity)
	manager := testcertificates.NewManager(t, certificateWallet)
	certificates := make([]*authcert.VerifiableCertificate, 0, 10)
	for range 10 {
		issued := manager.CertificateForTest().WithType("anvil membership").WithFieldValue("role", "member").IssueWithCertifier(certifier)
		certificates = append(certificates, issued.ToVerifiableCertificate(verifier.PubKey()))
	}
	body, err := json.Marshal(&auth.AuthMessage{
		Version: "0.1", MessageType: auth.MessageTypeCertificateResponse,
		IdentityKey: identity.PubKey(), Nonce: "dHlwaWNhbC1ub25jZS1ieXRlcy0zMi0tLS0tLS0tLS0=",
		InitialNonce: "dHlwaWNhbC1pbml0aWFsLW5vbmNlLWJ5dGVzLS0tLS0=",
		YourNonce:    "dHlwaWNhbC15b3VyLW5vbmNlLWJ5dGVzLS0tLS0tLS0=",
		Certificates: certificates, Signature: make([]byte, 72),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(body)*2 > int(maxBRC31HandshakeBody) {
		t.Fatalf("certificate handshake is %d bytes, less than two-fold margin under %d required", len(body), maxBRC31HandshakeBody)
	}
	req := httptest.NewRequest(http.MethodPost, "/.well-known/auth", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	(&Server{}).boundBRC31Body(brc31TestMux("POST /.well-known/auth"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(response, req)
	if response.Code != http.StatusNoContent {
		t.Fatalf("realistic certificate handshake = %d, want 204: %s", response.Code, response.Body.String())
	}
	t.Logf("10 typical certificates with keyrings: %d bytes", len(body))
}

func TestBRC31HandshakeDeclaredOver64KiBIsRefused(t *testing.T) {
	const bodySize = 64<<10 + 1
	reader := &brc31CountingReader{remaining: bodySize}
	req := httptest.NewRequest(http.MethodPost, "/.well-known/auth", reader)
	req.ContentLength = bodySize
	response := httptest.NewRecorder()
	(&Server{}).boundBRC31Body(brc31TestMux("POST /.well-known/auth"), http.NotFoundHandler()).ServeHTTP(response, req)
	if response.Code != http.StatusRequestEntityTooLarge || reader.read.Load() != 0 {
		t.Fatalf("declared %d-byte handshake = %d after %d bytes read, want 413 before read", bodySize, response.Code, reader.read.Load())
	}
}

func TestRealisticTenCertificateHandshakePasses(t *testing.T) {
	if maxBRC31HandshakeBody != 64<<10 {
		t.Fatalf("handshake cap = %d, want 65536", maxBRC31HandshakeBody)
	}
	srv, clientWallet, _ := certificateTestServerWithCertificates(t, 10)
	transport := newCertificateHTTPTransport(t, newPipeHTTPClient(t, srv.Handler()))
	peer := auth.NewPeer(&auth.PeerOptions{Wallet: clientWallet, Transport: transport})
	response := fetchWithCertificatePeer(t, peer, "/listMessages", `{"messageBox":"inbox"}`)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("ten-certificate handshake request = %d, want 200", response.StatusCode)
	}
}

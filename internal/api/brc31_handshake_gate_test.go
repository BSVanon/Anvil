package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func brc31HandshakeBody(t *testing.T, message auth.AuthMessage) []byte {
	t.Helper()
	body, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// TestBRC31HandshakeIdentityMustMatchNamedSession sends handshake messages
// naming an existing session. Those carrying another identity are refused
// before the middleware; the rest reach it unchanged.
func TestBRC31HandshakeIdentityMustMatchNamedSession(t *testing.T) {
	owner, _ := ec.NewPrivateKey()
	other, _ := ec.NewPrivateKey()
	manager := newBRC31SessionManager(time.Hour, 100)
	t.Cleanup(manager.Close)
	nonce := brc31LifecycleNonce(41)
	if err := manager.AddSession(&auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: owner.PubKey()}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{brc31Sessions: manager, brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: time.Second}
	var reached atomic.Int32
	handler := srv.boundBRC31Body(brc31TestMux("POST /.well-known/auth"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	message := func(kind auth.MessageType, identity *ec.PublicKey, yourNonce string) auth.AuthMessage {
		return auth.AuthMessage{Version: auth.AUTH_VERSION, MessageType: kind, IdentityKey: identity, YourNonce: yourNonce, Nonce: brc31LifecycleNonce(42)}
	}
	for _, test := range []struct {
		name    string
		method  string
		body    []byte
		header  string // identity header
		refused bool
	}{
		{name: "certificate request from another identity", body: brc31HandshakeBody(t, message(auth.MessageTypeCertificateRequest, other.PubKey(), nonce)), refused: true},
		{name: "certificate response from another identity", body: brc31HandshakeBody(t, message(auth.MessageTypeCertificateResponse, other.PubKey(), nonce)), refused: true},
		{name: "initial response from another identity", body: brc31HandshakeBody(t, message(auth.MessageTypeInitialResponse, other.PubKey(), nonce)), refused: true},
		// The body's identity is a handshake message's only identity: a body
		// with none is the middleware's to refuse (it cannot decode it), so the
		// gate passes it on.
		{name: "identity only in the header", body: brc31HandshakeBody(t, message(auth.MessageTypeCertificateResponse, nil, nonce)), header: other.PubKey().ToDERHex()},
		{name: "trailing data after the message", body: append(brc31HandshakeBody(t, message(auth.MessageTypeCertificateResponse, other.PubKey(), nonce)), []byte(" trailing")...), refused: true},
		{name: "certificate response from the session's identity", body: brc31HandshakeBody(t, message(auth.MessageTypeCertificateResponse, owner.PubKey(), nonce))},
		{name: "initial response from the session's identity", body: brc31HandshakeBody(t, message(auth.MessageTypeInitialResponse, owner.PubKey(), nonce))},
		{name: "names no existing session", body: brc31HandshakeBody(t, message(auth.MessageTypeCertificateResponse, other.PubKey(), brc31LifecycleNonce(43)))},
		{name: "another auth version", body: brc31HandshakeBody(t, auth.AuthMessage{Version: "0.2", MessageType: auth.MessageTypeCertificateResponse, IdentityKey: other.PubKey(), YourNonce: nonce})},
		{name: "not a handshake method", method: http.MethodPut, body: brc31HandshakeBody(t, message(auth.MessageTypeCertificateResponse, other.PubKey(), nonce))},
	} {
		t.Run(test.name, func(t *testing.T) {
			method := test.method
			if method == "" {
				method = http.MethodPost
			}
			before := reached.Load()
			request := httptest.NewRequest(method, "/.well-known/auth", bytes.NewReader(test.body))
			request.RemoteAddr = "198.51.100.41:1234"
			request.Header.Set("Content-Type", "application/json")
			if test.header != "" {
				request.Header.Set(brc104.HeaderIdentityKey, test.header)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if !test.refused {
				if response.Code != http.StatusNoContent || reached.Load() != before+1 {
					t.Fatalf("status %d, reached middleware %v; want it passed unchanged", response.Code, reached.Load() != before)
				}
				return
			}
			assertBRC31IdentityMismatch(t, response)
			if reached.Load() != before {
				t.Fatal("refused handshake message reached the middleware")
			}
		})
	}
	stored, err := manager.GetSession(nonce)
	if err != nil || stored.PeerIdentityKey.ToDERHex() != owner.PubKey().ToDERHex() {
		t.Fatalf("named session identity changed: %v", err)
	}
}

// TestBRC31InitialResponseCannotTakeOverSession signs a valid initial response
// with another key and names an existing session in it. The SDK would replace
// the session's identity with the signer's and mark it authenticated; the
// node refuses the message first.
func TestBRC31InitialResponseCannotTakeOverSession(t *testing.T) {
	_, nodeIdentity, nodeWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeIdentity})
	t.Cleanup(srv.Close)
	owner, _ := ec.NewPrivateKey()
	other, _ := ec.NewPrivateKey()
	sessionNonce, err := utils.CreateNonce(t.Context(), nodeWallet, wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.brc31Sessions.AddSession(&auth.PeerSession{SessionNonce: sessionNonce, PeerIdentityKey: owner.PubKey()}); err != nil {
		t.Fatal(err)
	}
	serverKey, err := nodeWallet.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	otherWallet, err := wallet.NewCompletedProtoWallet(other)
	if err != nil {
		t.Fatal(err)
	}
	initialNonce := brc31LifecycleNonce(44)
	sessionBytes, _ := base64.StdEncoding.DecodeString(sessionNonce)
	initialBytes, _ := base64.StdEncoding.DecodeString(initialNonce)
	signature, err := otherWallet.CreateSignature(t.Context(), wallet.CreateSignatureArgs{
		Data: append(sessionBytes, initialBytes...),
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID:   wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: auth.AUTH_PROTOCOL_ID},
			KeyID:        sessionNonce + " " + initialNonce,
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: serverKey.PublicKey},
		},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	body := brc31HandshakeBody(t, auth.AuthMessage{
		Version: auth.AUTH_VERSION, MessageType: auth.MessageTypeInitialResponse, IdentityKey: other.PubKey(),
		InitialNonce: initialNonce, YourNonce: sessionNonce, Signature: signature.Signature.Serialize(),
	})
	request := httptest.NewRequest(http.MethodPost, "/.well-known/auth", bytes.NewReader(body))
	request.RemoteAddr = "198.51.100.44:1234"
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)

	stored, err := srv.brc31Sessions.GetSession(sessionNonce)
	if err != nil {
		t.Fatal(err)
	}
	if stored.PeerIdentityKey.ToDERHex() != owner.PubKey().ToDERHex() || stored.IsAuthenticated {
		t.Fatalf("initial response from another key took over the session: identity changed %v, authenticated %v",
			stored.PeerIdentityKey.ToDERHex() != owner.PubKey().ToDERHex(), stored.IsAuthenticated)
	}
	assertBRC31IdentityMismatch(t, response)
}

// TestBRC31SessionWithoutIdentityMatchesNoRequest follows the canonical client
// library: a session whose peer identity is not established accepts no
// message.
func TestBRC31SessionWithoutIdentityMatchesNoRequest(t *testing.T) {
	someone, _ := ec.NewPrivateKey()
	manager := newBRC31SessionManager(time.Hour, 100)
	t.Cleanup(manager.Close)
	nonce := brc31LifecycleNonce(45)
	if err := manager.AddSession(&auth.PeerSession{SessionNonce: nonce, IsAuthenticated: true}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{brc31Sessions: manager, brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: time.Second}
	var reached atomic.Bool
	request := brc31PendingRequest(t.Context(), someone.PubKey(), nonce, brc31LifecycleNonce(46))
	body := request.Body.(*brc31CountingReader)
	response := httptest.NewRecorder()
	srv.boundBRC31Body(brc31TestMux("POST /listMessages"), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached.Store(true)
	})).ServeHTTP(response, request)
	assertBRC31IdentityMismatch(t, response)
	if body.read.Load() != 0 || reached.Load() {
		t.Fatalf("refused request read %d body bytes, reached middleware %v", body.read.Load(), reached.Load())
	}
}

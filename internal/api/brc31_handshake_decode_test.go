package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// The bodies in these tests are raw JSON strings, so they can carry what a
// by-value json.Marshal never produces: an identityKey named twice, or a null
// identityKey after the real one. The middleware decodes a handshake body as
// an auth.AuthMessage, whose decoder reads identityKey as a string (the last
// duplicate wins, a null changes nothing), so the gate must read the same key.

// brc31HandshakeMembers is a handshake message's members, without braces,
// for kind from identity naming the session yourNonce.
func brc31HandshakeMembers(kind auth.MessageType, identity, yourNonce string) string {
	return fmt.Sprintf(`"version":%q,"messageType":%q,"identityKey":%q,"nonce":%q,"initialNonce":%q,"yourNonce":%q`,
		auth.AUTH_VERSION, kind, identity, brc31LifecycleNonce(52), brc31LifecycleNonce(53), yourNonce)
}

func postBRC31RawHandshake(handler http.Handler, body, identityHeader, remote string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/.well-known/auth", strings.NewReader(body))
	request.RemoteAddr = remote
	request.Header.Set("Content-Type", "application/json")
	if identityHeader != "" {
		request.Header.Set(brc104.HeaderIdentityKey, identityHeader)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

// TestBRC31HandshakeGateReadsTheMiddlewaresIdentity sends handshake bodies
// that name an existing session and whose identityKey a pointer decode and
// the middleware's string decode read differently. The gate must act on the
// identity the middleware will act on, and never on the identity header.
func TestBRC31HandshakeGateReadsTheMiddlewaresIdentity(t *testing.T) {
	owner, _ := ec.NewPrivateKey()
	other, _ := ec.NewPrivateKey()
	ownerHex, otherHex := owner.PubKey().ToDERHex(), other.PubKey().ToDERHex()
	manager := newBRC31SessionManager(time.Hour, 100)
	t.Cleanup(manager.Close)
	nonce := brc31LifecycleNonce(51)
	if err := manager.AddSession(&auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: owner.PubKey()}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{brc31Sessions: manager, brc31Waits: newBRC31WaitAdmission(false, 1), brc31WaitTimeout: time.Second}
	var reached atomic.Int32
	handler := srv.boundBRC31Body(brc31TestMux("POST /.well-known/auth"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	type row struct {
		name    string
		body    string
		header  string // identity header
		refused bool
	}
	var rows []row
	for _, kind := range []auth.MessageType{auth.MessageTypeCertificateRequest, auth.MessageTypeCertificateResponse, auth.MessageTypeInitialResponse} {
		rows = append(rows,
			row{name: string(kind) + ": a leading invalid identityKey, then another identity",
				body: `{"identityKey":"00",` + brc31HandshakeMembers(kind, otherHex, nonce) + `}`, refused: true},
			row{name: string(kind) + ": another identity, then a trailing null identityKey, with the session's identity header",
				body: `{` + brc31HandshakeMembers(kind, otherHex, nonce) + `,"identityKey":null}`, header: ownerHex, refused: true},
			row{name: string(kind) + ": the session's identity, then a trailing null identityKey, with another identity header",
				body: `{` + brc31HandshakeMembers(kind, ownerHex, nonce) + `,"identityKey":null}`, header: otherHex},
			row{name: string(kind) + ": a leading invalid identityKey, then the session's identity",
				body: `{"identityKey":"00",` + brc31HandshakeMembers(kind, ownerHex, nonce) + `}`},
		)
	}
	rows = append(rows,
		row{name: "a JSON null body is the middleware's to refuse", body: `null`, header: ownerHex},
		row{name: "an identity only in the header is the middleware's to refuse",
			body: fmt.Sprintf(`{"version":%q,"messageType":"certificateResponse","yourNonce":%q}`, auth.AUTH_VERSION, nonce), header: otherHex},
	)
	for _, test := range rows {
		t.Run(test.name, func(t *testing.T) {
			before := reached.Load()
			response := postBRC31RawHandshake(handler, test.body, test.header, "198.51.100.51:1234")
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
	lookup := manager.sessionForWait(nonce)
	if lookup.identity != ownerHex || lookup.state != brc31SessionPending {
		t.Fatalf("named session changed: identity is owner %v, state %d", lookup.identity == ownerHex, lookup.state)
	}
}

// TestBRC31UndecodableHandshakeIsRefusedByTheMiddleware sends handshake bodies
// that the middleware's own decoding call cannot decode, each naming an
// existing session and carrying that session's identity in the header. The
// gate passes them on, and the middleware refuses each exactly as it refuses
// the same body on its own: no session is created or changed.
func TestBRC31UndecodableHandshakeIsRefusedByTheMiddleware(t *testing.T) {
	_, nodeIdentity, nodeWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeIdentity})
	t.Cleanup(srv.Close)
	reference := middleware.NewAuth(nodeWallet, middleware.WithAuthSessionManager(auth.NewSessionManager())).HTTPHandler(http.NotFoundHandler())
	owner, _ := ec.NewPrivateKey()
	other, _ := ec.NewPrivateKey()
	ownerHex, otherHex := owner.PubKey().ToDERHex(), other.PubKey().ToDERHex()
	nonce := brc31LifecycleNonce(54)
	if err := srv.brc31Sessions.AddSession(&auth.PeerSession{SessionNonce: nonce, PeerIdentityKey: owner.PubKey()}); err != nil {
		t.Fatal(err)
	}
	version := fmt.Sprintf(`"version":%q`, auth.AUTH_VERSION)
	for _, test := range []struct{ name, body string }{
		{name: "only an invalid identityKey", body: `{` + version + `,"messageType":"certificateResponse","identityKey":"00","yourNonce":"` + nonce + `"}`},
		{name: "only a null identityKey", body: `{` + version + `,"messageType":"certificateResponse","identityKey":null,"yourNonce":"` + nonce + `"}`},
		{name: "no identityKey", body: `{` + version + `,"messageType":"initialResponse","yourNonce":"` + nonce + `"}`},
		{name: "a messageType of the wrong JSON type", body: `{` + version + `,"messageType":7,"identityKey":"` + otherHex + `","yourNonce":"` + nonce + `"}`},
		{name: "certificates of the wrong JSON type", body: `{` + version + `,"messageType":"certificateResponse","identityKey":"` + otherHex + `","yourNonce":"` + nonce + `","certificates":"x"}`},
		{name: "a truncated message", body: `{` + version + `,"messageType":"certificateResponse","identityKey":"` + otherHex + `"`},
		{name: "an array", body: `[]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var message auth.AuthMessage
			if err := json.NewDecoder(bytes.NewReader([]byte(test.body))).Decode(&message); err == nil {
				t.Fatal("the middleware's decoding call decoded the body")
			}
			sessionsBefore, _ := srv.brc31Sessions.sizes()
			actual := postBRC31RawHandshake(srv.Handler(), test.body, ownerHex, "198.51.100.54:1234")
			control := postBRC31RawHandshake(reference, test.body, ownerHex, "198.51.100.54:1234")
			if actual.Code < 400 || actual.Code != control.Code || actual.Body.String() != control.Body.String() {
				t.Fatalf("node answered %d %q, middleware alone %d %q; want the middleware's refusal",
					actual.Code, actual.Body.String(), control.Code, control.Body.String())
			}
			if sessionsAfter, _ := srv.brc31Sessions.sizes(); sessionsAfter != sessionsBefore {
				t.Fatalf("sessions %d -> %d after an undecodable handshake", sessionsBefore, sessionsAfter)
			}
			assertBRC31SessionKept(t, srv.brc31Sessions, nonce, ownerHex)
		})
	}
}

// assertBRC31SessionKept checks that the session under nonce still has
// identity and is not authenticated, both in the SDK's view and in the
// node's.
func assertBRC31SessionKept(t *testing.T, manager *brc31SessionManager, nonce, identity string) {
	t.Helper()
	stored, err := manager.GetSession(nonce)
	if err != nil {
		t.Fatal(err)
	}
	lookup := manager.sessionForWait(nonce)
	if brc31IdentityOf(stored) != identity || lookup.identity != identity {
		t.Fatalf("session identity changed: SDK view is the owner %v, node view is the owner %v",
			brc31IdentityOf(stored) == identity, lookup.identity == identity)
	}
	if stored.IsAuthenticated || lookup.state != brc31SessionPending {
		t.Fatalf("session authenticated by another key: SDK %v, node state %d", stored.IsAuthenticated, lookup.state)
	}
}

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/testcertificates"
)

// These tests send whole handshake messages, validly signed by one key and
// naming a session another key opened, through the node's real middleware
// and SDK. Each body is a raw JSON string with an identityKey named twice:
// an invalid one first, or a null one last with the session owner's
// identity in the header.

// brc31CaptureTransport keeps the messages a client peer sends instead of
// delivering them.
type brc31CaptureTransport struct {
	sent   []*auth.AuthMessage
	onData func(context.Context, *auth.AuthMessage) error
}

func (c *brc31CaptureTransport) Send(_ context.Context, message *auth.AuthMessage) error {
	c.sent = append(c.sent, message)
	return nil
}

func (c *brc31CaptureTransport) OnData(callback func(context.Context, *auth.AuthMessage) error) error {
	c.onData = callback
	return nil
}

func (c *brc31CaptureTransport) GetRegisteredOnData() (func(context.Context, *auth.AuthMessage) error, error) {
	return c.onData, nil
}

// brc31JSONByteList writes b as the JSON number array auth.AuthMessage uses
// for its byte fields.
func brc31JSONByteList(b []byte) string {
	numbers := make([]string, len(b))
	for i, v := range b {
		numbers[i] = fmt.Sprint(v)
	}
	return "[" + strings.Join(numbers, ",") + "]"
}

// brc31SignedMembers is the members, without braces, of the go-sdk wire
// encoding of a message the SDK itself signed: certificates and signatures
// cannot be written by hand.
func brc31SignedMembers(t *testing.T, message *auth.AuthMessage) string {
	t.Helper()
	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded[1 : len(encoded)-1])
}

// brc31CertificateMessage is a certificate request or response, signed by a
// client holding a certificate the server accepts, naming serverNonce.
func brc31CertificateMessage(t *testing.T, srv *Server, certifier *ec.PrivateKey, client *ec.PrivateKey, serverNonce string, kind auth.MessageType) *auth.AuthMessage {
	t.Helper()
	baseWallet, err := wallet.NewCompletedProtoWallet(client)
	if err != nil {
		t.Fatal(err)
	}
	certificateWallet := wallet.NewTestWallet(t, client)
	testcertificates.NewManager(t, certificateWallet).CertificateForTest().
		WithType(brc31MassCertificateType).WithFieldValue("role", "member").IssueWithCertifier(certifier)
	clientWallet := certificateClientWallet{Interface: baseWallet, certificates: certificateWallet}
	serverIdentity, err := srv.nodeWallet.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	clientSessions := auth.NewSessionManager()
	if err := clientSessions.AddSession(&auth.PeerSession{
		SessionNonce: brc31LifecycleNonce(61), PeerNonce: serverNonce, PeerIdentityKey: serverIdentity.PublicKey, IsAuthenticated: true,
	}); err != nil {
		t.Fatal(err)
	}
	capture := &brc31CaptureTransport{}
	peer := auth.NewPeer(&auth.PeerOptions{Wallet: clientWallet, Transport: capture, SessionManager: clientSessions})
	if kind == auth.MessageTypeCertificateRequest {
		// An empty request asks for nothing back, so the server answers it
		// without starting its own handshake with the client.
		err = peer.RequestCertificates(t.Context(), serverIdentity.PublicKey, utils.RequestedCertificateSet{}, 0)
	} else {
		requested := brc31TestCertificateRequest(t)
		requested.Certifiers = []*ec.PublicKey{certifier.PubKey()}
		certificates, certErr := utils.GetVerifiableCertificates(context.Background(), &utils.GetVerifiableCertificatesOptions{
			Wallet: clientWallet, RequestedCertificates: requested, VerifierIdentityKey: serverIdentity.PublicKey,
		})
		if certErr != nil || len(certificates) == 0 {
			t.Fatalf("client certificates = %d, %v; want the issued one", len(certificates), certErr)
		}
		err = peer.SendCertificateResponse(t.Context(), serverIdentity.PublicKey, certificates)
	}
	if err != nil || len(capture.sent) != 1 || capture.sent[0].MessageType != kind {
		t.Fatalf("client sent %d messages, %v; want one %s", len(capture.sent), err, kind)
	}
	return capture.sent[0]
}

// TestBRC31SplicedCertificateMessageCannotUseAnotherSession sends a
// certificate request and a certificate response signed by a certified key
// that names a session another key opened. Neither may be processed: the
// session keeps its identity and is never authenticated by the signer.
func TestBRC31SplicedCertificateMessageCannotUseAnotherSession(t *testing.T) {
	for _, kind := range []auth.MessageType{auth.MessageTypeCertificateRequest, auth.MessageTypeCertificateResponse} {
		for _, form := range []string{"leading invalid identityKey", "trailing null identityKey"} {
			t.Run(string(kind)+", "+form, func(t *testing.T) {
				srv, certifier := brc31MassCertificateServer(t)
				owner, _ := ec.NewPrivateKey()
				other, _ := ec.NewPrivateKey()
				ownerHex := owner.PubKey().ToDERHex()
				serverNonce, err := utils.CreateNonce(t.Context(), srv.nodeWallet, wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
				if err != nil {
					t.Fatal(err)
				}
				if err := srv.brc31Sessions.AddSession(&auth.PeerSession{SessionNonce: serverNonce, PeerIdentityKey: owner.PubKey()}); err != nil {
					t.Fatal(err)
				}
				members := brc31SignedMembers(t, brc31CertificateMessage(t, srv, certifier, other, serverNonce, kind))
				body, header := `{"identityKey":"00",`+members+`}`, ""
				if form == "trailing null identityKey" {
					body, header = `{`+members+`,"identityKey":null}`, ownerHex
				}
				response := postBRC31RawHandshake(srv.Handler(), body, header, "198.51.100.61:1234")
				assertBRC31SessionKept(t, srv.brc31Sessions, serverNonce, ownerHex)
				assertBRC31IdentityMismatch(t, response)
			})
		}
	}
}

// TestBRC31SplicedInitialResponseCannotTakeOverSession sends an initial
// response validly signed by another key that names an existing session. The
// SDK would give the session the signer's identity and authenticate it.
func TestBRC31SplicedInitialResponseCannotTakeOverSession(t *testing.T) {
	for _, form := range []string{"leading invalid identityKey", "trailing null identityKey"} {
		t.Run(form, func(t *testing.T) {
			_, nodeIdentity, nodeWallet := newKeyWallet(t)
			srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeIdentity})
			t.Cleanup(srv.Close)
			owner, _ := ec.NewPrivateKey()
			other, _ := ec.NewPrivateKey()
			ownerHex := owner.PubKey().ToDERHex()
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
			initialNonce := brc31LifecycleNonce(62)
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
			members := fmt.Sprintf(`"version":%q,"messageType":"initialResponse","identityKey":%q,"initialNonce":%q,"yourNonce":%q,"signature":%s`,
				auth.AUTH_VERSION, other.PubKey().ToDERHex(), initialNonce, sessionNonce, brc31JSONByteList(signature.Signature.Serialize()))
			body, header := `{"identityKey":"00",`+members+`}`, ""
			if form == "trailing null identityKey" {
				body, header = `{`+members+`,"identityKey":null}`, ownerHex
			}
			response := postBRC31RawHandshake(srv.Handler(), body, header, "198.51.100.62:1234")
			assertBRC31SessionKept(t, srv.brc31Sessions, sessionNonce, ownerHex)
			assertBRC31IdentityMismatch(t, response)
		})
	}
}

// TestBRC31InitialRequestBindsTheBodysIdentity sends initial requests whose
// identityKey is named twice. The session the SDK creates carries the
// identity the middleware decoded, and it must count against the client that
// sent the request, not the shared unattributed source.
func TestBRC31InitialRequestBindsTheBodysIdentity(t *testing.T) {
	for _, form := range []string{"leading invalid identityKey", "trailing null identityKey"} {
		t.Run(form, func(t *testing.T) {
			_, nodeIdentity, nodeWallet := newKeyWallet(t)
			srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeIdentity})
			t.Cleanup(srv.Close)
			client, _ := ec.NewPrivateKey()
			other, _ := ec.NewPrivateKey()
			members := fmt.Sprintf(`"version":%q,"messageType":"initialRequest","identityKey":%q,"initialNonce":%q`,
				auth.AUTH_VERSION, client.PubKey().ToDERHex(), brc31LifecycleNonce(63))
			body, header := `{"identityKey":"00",`+members+`}`, ""
			if form == "trailing null identityKey" {
				body, header = `{`+members+`,"identityKey":null}`, other.PubKey().ToDERHex()
			}
			const source = "203.0.113.63"
			response := postBRC31RawHandshake(srv.Handler(), body, header, source+":1234")
			if response.Code != http.StatusOK {
				t.Fatalf("initial request status = %d %q, want 200", response.Code, response.Body.String())
			}
			if got := srv.brc31Sessions.sourceSize(source); got != 1 {
				t.Fatalf("client source holds %d sessions, want 1", got)
			}
			if got := srv.brc31Sessions.sourceSize(brc31UnattributedSource); got != 0 {
				t.Fatalf("unattributed source holds %d sessions, want 0", got)
			}
			srv.brc31Sessions.mu.RLock()
			bindings := len(srv.brc31Sessions.bindings)
			srv.brc31Sessions.mu.RUnlock()
			if bindings != 0 {
				t.Fatalf("%d source bindings outlived the initial request", bindings)
			}
		})
	}
}

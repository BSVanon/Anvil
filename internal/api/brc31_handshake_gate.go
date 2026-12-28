package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// isBRC31Handshake reports whether the auth middleware treats r as a
// handshake (non-general) message: POST to /.well-known/auth. Any other
// request carrying BRC-104 headers is a general message, whatever its path.
func isBRC31Handshake(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/.well-known/auth"
}

// decodeBRC31Handshake decodes body with the call the auth middleware uses
// for a handshake message (go-bsv-middleware v0.16.5 auth_message.go
// extractNonGeneralAuthMessage): json.NewDecoder(body).Decode into an
// auth.AuthMessage, whose own UnmarshalJSON (go-sdk auth/types.go) reads
// identityKey as a string, the last duplicate winning and a null leaving it
// unchanged, then parses it. The same bytes therefore give the gate and the
// middleware the same identity and nonces, or both an error. A decode that
// succeeds always yields an identity, so the middleware's identity-header
// fallback never runs and the header plays no part here. The SDK's decoder
// dereferences nil on a JSON null body; that panic is returned here as an
// error, and the same body panics in the middleware's decode before the SDK
// processes any message.
func decodeBRC31Handshake(body []byte) (auth.AuthMessage, error) {
	return decodeBRC31HandshakeWith(json.NewDecoder(bytes.NewReader(body)).Decode)
}

func decodeBRC31HandshakeWith(decode func(any) error) (message auth.AuthMessage, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("decode handshake message: %v", recovered)
		}
	}()
	err = decode(&message)
	return message, err
}

// acceptBRC31Handshake inspects only the bounded bytes the route wrapper has
// already read and will pass on to the middleware unchanged. It decodes them
// as the middleware does (decodeBRC31Handshake), so the identity it checks is
// the one the SDK verifies and stores, and applies the canonical client
// library's session-identity rule before the SDK sees the message: a
// certificate request or response naming an existing session must carry the
// identity stored in it, and an initial response may not replace a session's
// identity. An initial request from an attributed client binds the session it
// creates to that client's source. A body that cannot be decoded is passed on,
// and the middleware refuses it before any session is touched; a message of
// another auth version, or naming no existing session, also passes unchanged.
// done, valid when ok is true, must run when the request ends.
func (s *Server) acceptBRC31Handshake(w http.ResponseWriter, r *http.Request, body []byte) (done func(), ok bool) {
	done = func() {}
	if s.brc31Sessions == nil || !isBRC31Handshake(r) {
		return done, true
	}
	message, err := decodeBRC31Handshake(body)
	if err != nil || message.Version != auth.AUTH_VERSION {
		return done, true
	}
	switch message.MessageType {
	case auth.MessageTypeInitialRequest:
		// The SDK refuses an initial request with no initial nonce before it
		// creates a session, so there is nothing to bind.
		if message.InitialNonce == "" || s.brc31Waits == nil {
			return done, true
		}
		if source, attributed := s.brc31Waits.sessionSourceKey(r); attributed {
			binding := s.brc31Sessions.bindInitialSource(message.IdentityKey, message.InitialNonce, source)
			return func() { s.brc31Sessions.unbindInitialSource(binding) }, true
		}
	case auth.MessageTypeInitialResponse:
		lookup := s.brc31Sessions.sessionForWait(message.YourNonce)
		if lookup.state != brc31SessionMissing && lookup.identity != "" && !sameBRC31Identity(message.IdentityKey, lookup.identity) {
			writeBRC31AuthenticationFailed(w, r)
			return nil, false
		}
	case auth.MessageTypeCertificateRequest, auth.MessageTypeCertificateResponse:
		lookup := s.brc31Sessions.sessionForWait(message.YourNonce)
		if lookup.state != brc31SessionMissing && !sameBRC31Identity(message.IdentityKey, lookup.identity) {
			writeBRC31AuthenticationFailed(w, r)
			return nil, false
		}
	}
	return done, true
}

type memberCertificateProof struct {
	sessionNonce string
	identity     string
}

// emptyMemberCertificateProof identifies the proof opportunity but grants
// nothing. boundBRC31Body records it only after go-sdk has processed this
// message successfully, including its certificate-response signature check.
func emptyMemberCertificateProof(r *http.Request, body []byte) (memberCertificateProof, bool) {
	if !isBRC31Handshake(r) {
		return memberCertificateProof{}, false
	}
	message, err := decodeBRC31Handshake(body)
	if err != nil || message.Version != auth.AUTH_VERSION || message.MessageType != auth.MessageTypeCertificateResponse ||
		len(message.Certificates) != 0 || message.IdentityKey == nil || message.YourNonce == "" {
		return memberCertificateProof{}, false
	}
	return memberCertificateProof{sessionNonce: message.YourNonce, identity: message.IdentityKey.ToDERHex()}, true
}

// normalizeEmptyCertificateResponseForSDK preserves the original message unless
// go-sdk verifies that its sender signed nil certificates. go-sdk v1.7.9 signs
// nil as JSON null, then its AuthMessage wire marshaler emits an empty array;
// its receiver otherwise re-marshals that array and rejects its own signature.
// The asymmetry is go-sdk v1.7.9 auth/peer.go:1217-1238 versus auth/types.go:133-162 and auth/peer.go:926-954.
// The normalized body is still processed by Peer.handleCertificateResponse,
// which remains the authority; this pre-check only selects the wire shape.
func (s *Server) normalizeEmptyCertificateResponseForSDK(r *http.Request, body []byte) []byte {
	if s.nodeWallet == nil || s.brc31Sessions == nil {
		return body
	}
	message, err := decodeBRC31Handshake(body)
	if err != nil || message.IdentityKey == nil || message.Nonce == "" || message.YourNonce == "" {
		return body
	}
	session, err := s.brc31Sessions.GetSession(message.YourNonce)
	if err != nil || session == nil || session.PeerIdentityKey == nil || !sameBRC31Identity(message.IdentityKey, session.PeerIdentityKey.ToDERHex()) {
		return body
	}
	signature, err := ec.ParseSignature(message.Signature)
	if err != nil {
		return body
	}
	result, err := s.nodeWallet.VerifySignature(r.Context(), wallet.VerifySignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: auth.AUTH_PROTOCOL_ID},
			KeyID:      message.Nonce + " " + session.SessionNonce,
			Counterparty: wallet.Counterparty{
				Type: wallet.CounterpartyTypeOther, Counterparty: message.IdentityKey,
			},
		},
		Data: []byte("null"), Signature: signature,
	}, "")
	if err != nil || result == nil || !result.Valid {
		return body
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(body, &object); err != nil {
		return body
	}
	object["certificates"] = json.RawMessage("null")
	normalized, err := json.Marshal(object)
	if err != nil {
		return body
	}
	return normalized
}

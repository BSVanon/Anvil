package api

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/bsv-blockchain/go-sdk/auth/transports"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

const logLeakAuthPath = "/.well-known/auth"

func logLeakHandshake() logLeakCountedProbe {
	return logLeakBoxProbe(false, func(c *logLeakBoxCall, success bool) int {
		t := c.t
		node, nodeID, nodeWallet := newKeyWallet(t)
		srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeID})
		t.Cleanup(srv.Close)
		if !success {
			answer := c.request(srv, nil, http.MethodPost, logLeakAuthPath,
				logLeakBoxMarshal(t, logLeakBoxJSON{"initialNonce": c.s.Body}), nil)
			c.checkPrivacy(answer, c.s.Find("body", string(answer.body)))
			admitInvalidHandshake.withHeaders(brc31NosniffHeaders.header(false)).
				check(t, answer.code, answer.header, string(answer.body), c.s)
			count, _ := srv.brc31Sessions.sizes()
			require.Zero(t, count)
			return 0
		}

		_, _, client := newKeyWallet(t)
		wire := &logLeakSignedHeaders{t: t, sentinels: &c.s, checkHandshake: c.handshakeResponse(srv)}
		transport, err := transports.NewSimplifiedHTTPTransport(&transports.SimplifiedHTTPTransportOptions{
			BaseURL: "https://node.invalid",
			Client: &http.Client{Transport: wire.wrap(testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
				res := c.serve(t, srv, r)
				c.successHeader = res.Header
				return res, nil
			}))},
		})
		require.NoError(t, err)
		peer := auth.NewPeer(&auth.PeerOptions{Wallet: client, Transport: transport, Logger: slog.New(slog.DiscardHandler)})
		session, err := peer.GetAuthenticatedSession(t.Context(), node.PubKey(), 1000)
		require.NoError(t, err)
		require.True(t, session.IsAuthenticated)
		count, _ := srv.brc31Sessions.sizes()
		require.Equal(t, 1, count)
		checkLogLeak(t, c.id, c.s.InOutput(c.capture.Finish()))
		return count
	})
}

func (c *logLeakBoxCall) handshakeResponse(srv *Server) func(*http.Response, string, string) error {
	return func(res *http.Response, nonce, identity string) error {
		// AuthFetch dispatches transport calls on its own goroutine. A
		// failed assertion must give the transport an error so Fetch can return.
		if !c.t.Run("setup handshake", func(t *testing.T) {
			c.checkedHandshakeResponse(t, srv, res, nonce, identity)
		}) {
			return errors.New("setup handshake response check failed")
		}
		return nil
	}
}

func auditLogLeakHandshakeRequest(r *http.Request, s *testlog.Sentinels) (nonce, identity string, err error) {
	values, err := logLeakRequestValues(r, *s)
	if err != nil {
		return "", "", err
	}
	for _, field := range values {
		if field.Surface != "body" {
			continue
		}
		switch field.Name {
		case "initialNonce":
			nonce = field.Value
		case "identityKey":
			identity = field.Value
		}
	}
	if nonce == "" || identity == "" {
		return "", "", errors.New("setup handshake request missing initialNonce or identityKey")
	}
	s.RegisterExact("handshake client nonce", nonce)
	s.RegisterExact("handshake client identity", identity)
	return nonce, identity, checkLogLeakRequestValues(values, *s)
}

// BRC-104 §6.2 and §6.5 carry the initial handshake in the response
// headers and the initialResponse JSON object.
func (c *logLeakBoxCall) checkedHandshakeResponse(t *testing.T, srv *Server, res *http.Response, nonce, identity string) {
	t.Helper()
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, []string{"application/json"}, res.Header.Values("Content-Type"))
	body := logLeakResponse(t, res)
	res.Body = io.NopCloser(strings.NewReader(body))
	var message auth.AuthMessage
	require.NoError(t, json.Unmarshal([]byte(body), &message))
	require.Equal(t, srv.identityPub, message.IdentityKey.ToDERHex())
	stored, err := srv.brc31Sessions.GetSession(message.Nonce)
	require.NoError(t, err)
	require.Equal(t, identity, brc31IdentityOf(stored))
	require.Equal(t, nonce, stored.PeerNonce)
	require.NotEmpty(t, message.Signature)
	signature := hex.EncodeToString(message.Signature)
	c.s.RegisterExact("handshake session nonce", stored.SessionNonce)
	c.s.RegisterExact("handshake signature hex", signature)
	c.s.RegisterExact("handshake signature base64", base64.StdEncoding.EncodeToString(message.Signature))
	c.s.RegisterExact("handshake signature bytes", logLeakBoxMarshal(t, wallet.BytesList(message.Signature)))
	// BRC-103 §6.1 requires initialNonce in initialResponse. The pinned SDK
	// sends the same session nonce in the BRC-104 §6.5 nonce field.
	expectedMessage := &auth.AuthMessage{
		Version: auth.AUTH_VERSION, MessageType: auth.MessageTypeInitialResponse,
		IdentityKey: message.IdentityKey, Nonce: stored.SessionNonce, InitialNonce: stored.SessionNonce,
		YourNonce: nonce, Signature: message.Signature,
	}
	if gate := srv.certificateGate.Gate; gate != nil {
		expectedMessage.RequestedCertificates = *gate.RequestedCertificates()
		for _, certifier := range expectedMessage.RequestedCertificates.Certifiers {
			c.s.RegisterExact("configured certifier identity", certifier.ToDERHex())
		}
	}
	expected := logLeakBoxMarshal(t, expectedMessage)
	requireLogLeakJSONEq(t, expected, body)
	require.ElementsMatch(t, c.s.Find("body", expected), c.s.Find("body", body))

	headers := res.Header.Clone()
	for name, want := range map[string]string{
		brc104.HeaderYourNonce: nonce, brc104.HeaderNonce: stored.SessionNonce, brc104.HeaderSignature: signature,
	} {
		require.Equal(t, []string{want}, headers.Values(name), name)
		headers.Del(name)
	}
	checkLogLeak(t, c.id+"/handshake headers", append(c.s.InHeaders(headers), c.s.InHeaders(res.Trailer)...))
}

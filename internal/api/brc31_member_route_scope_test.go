package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type memberRouteScopeServer struct {
	server *Server
	client *authhttp.AuthFetch
	wire   *memberRouteWireResponse
}

type memberRouteWireResponse struct {
	mu     sync.Mutex
	status int
	code   string
}

type memberRouteRecordingTransport struct {
	base http.RoundTripper
	wire *memberRouteWireResponse
}

func (t memberRouteRecordingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil || request.URL.Path == "/.well-known/auth" {
		return response, err
	}
	raw, readErr := io.ReadAll(response.Body)
	if readErr != nil {
		return nil, readErr
	}
	_ = response.Body.Close()
	response.Body = io.NopCloser(bytes.NewReader(raw))
	var coded struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &coded)
	t.wire.mu.Lock()
	t.wire.status, t.wire.code = response.StatusCode, coded.Code
	t.wire.mu.Unlock()
	return response, nil
}

func newMemberRouteScopeServer(t *testing.T, member *ec.PrivateKey, memberWallet wallet.Interface, allow bool) memberRouteScopeServer {
	t.Helper()
	_, nodeHex, nodeWallet := newKeyWallet(t)
	outsider, _, _ := newKeyWallet(t)
	gate := apiCertificateGate(t, outsider)
	messages, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = messages.Close() })
	homes := messaging.NewPrivateHomeStore(messages, messaging.PrivateHomeOptions{
		MaxMembers: 5, MaxTTL: 3600, AllowedHomes: []string{nodeHex},
	})
	claim := signedHTTPPrivateHome(t, member, []string{nodeHex}, time.Now().UnixMilli())
	if err := homes.Apply(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	registrar := gateway.NewRegistrar(
		filepath.Join(t.TempDir(), "sites"), filepath.Join(t.TempDir(), "registrations"), "route-scope.invalid", gate, nil,
	)
	allowed := []string(nil)
	if allow {
		allowed = []string{member.PubKey().ToDERHex()}
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"member":true}`) })
	server := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex, AuthToken: "route-scope-token", MsgStore: messages,
		MessageboxRateLimit: 1000, MessageboxRateBurst: 2000,
		BRC31CertificateWait: 10 * time.Millisecond,
		CertificateGate:      CertificateAdmission{Gate: gate, RequireSender: true, Registration: registrar},
		MessagingPolicy:      MessagingPolicy{PrivateHomes: homes},
		MemberGASP:           MemberGASPConfig{SyncResponse: ok, ForeignNode: ok, AllowedPeers: allowed},
	})
	t.Cleanup(server.Close)
	httpClient := newPipeHTTPClient(t, server.Handler())
	wire := &memberRouteWireResponse{}
	httpClient.Transport = memberRouteRecordingTransport{base: httpClient.Transport, wire: wire}
	client := authhttp.New(memberWallet, authhttp.WithHttpClient(httpClient))
	return memberRouteScopeServer{server: server, client: client, wire: wire}
}

func routeScopeRequest(t *testing.T, target memberRouteScopeServer, pattern string) (int, string) {
	t.Helper()
	method, path, ok := strings.Cut(pattern, " ")
	if !ok {
		t.Fatalf("invalid mux pattern %q", pattern)
	}
	path = strings.NewReplacer(
		"{domain}", "route-scope.invalid", "{entry}", "entry", "{identity}", "identity",
		"{manager}", "manager", "{txid}", strings.Repeat("0", 64),
	).Replace(path)
	var body []byte
	if method != http.MethodGet {
		body = []byte(`{}`)
	}
	target.wire.mu.Lock()
	target.wire.status, target.wire.code = 0, ""
	target.wire.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	response, err := target.client.Fetch(ctx, "http://anvil.test"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: method, Headers: map[string]string{"Content-Type": "application/json"}, Body: body,
	})
	if err != nil {
		target.wire.mu.Lock()
		status, code := target.wire.status, target.wire.code
		target.wire.mu.Unlock()
		if status == 0 {
			t.Fatalf("%s: %v", pattern, err)
		}
		return status, code
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("%s: %v", pattern, err)
	}
	var coded struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &coded)
	return response.StatusCode, coded.Code
}

func TestMemberCertificateExemptionIsScopedToRegisteredMemberRoutes(t *testing.T) {
	member, _, memberWallet := newKeyWallet(t)
	base := newMemberRouteScopeServer(t, member, memberWallet, false)
	exempt := newMemberRouteScopeServer(t, member, memberWallet, true)

	status, _ := routeScopeRequest(t, exempt, "POST /member/requestSyncResponse")
	if status != http.StatusOK {
		t.Fatalf("member route status = %d, want 200", status)
	}

	patterns := make([]string, 0, len(exempt.server.brc31BodyPatterns))
	for pattern := range exempt.server.brc31BodyPatterns {
		if pattern == "POST /.well-known/auth" || pattern == "POST /member/requestSyncResponse" || pattern == "POST /member/requestForeignGASPNode" {
			continue
		}
		patterns = append(patterns, pattern)
	}
	sort.Strings(patterns)
	if len(patterns) == 0 {
		t.Fatal("authenticated mux registered no non-member routes")
	}
	seenHomeGet := false
	for _, pattern := range patterns {
		if pattern == "GET /messages/home" {
			seenHomeGet = true
		}
		t.Run(strings.ReplaceAll(pattern, "/", "_"), func(t *testing.T) {
			baseStatus, baseCode := routeScopeRequest(t, base, pattern)
			gotStatus, gotCode := routeScopeRequest(t, exempt, pattern)
			if gotStatus != baseStatus || gotCode != baseCode {
				t.Fatalf("certificate-less allowlisted member = %d/%q, base = %d/%q", gotStatus, gotCode, baseStatus, baseCode)
			}
		})
	}
	if !seenHomeGet {
		t.Fatal("registered route table did not include GET /messages/home")
	}
}

func TestClaimingAllowlistedIdentityWithoutItsKeyNeverAuthenticates(t *testing.T) {
	member, _, memberWallet := newKeyWallet(t)
	target := newMemberRouteScopeServer(t, member, memberWallet, true)
	initial := &auth.AuthMessage{
		Version: auth.AUTH_VERSION, MessageType: auth.MessageTypeInitialRequest,
		IdentityKey: member.PubKey(), InitialNonce: brc31LifecycleNonce(71),
	}
	body, err := json.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	response := postBRC31RawHandshake(target.server.Handler(), string(body), "", "198.51.100.71:1234")
	if response.Code != http.StatusOK {
		t.Fatalf("unsigned initial request = %d %q", response.Code, response.Body.String())
	}
	var initialResponse auth.AuthMessage
	if err := json.Unmarshal(response.Body.Bytes(), &initialResponse); err != nil {
		t.Fatal(err)
	}
	stored, err := target.server.brc31Sessions.GetSession(initialResponse.Nonce)
	if err != nil || stored.IsAuthenticated {
		t.Fatalf("session after claimed-key initial request = %+v, %v", stored, err)
	}

	attacker, _, attackerWallet := newKeyWallet(t)
	messageNonce := brc31LifecycleNonce(72)
	signed, err := attackerWallet.CreateSignature(context.Background(), wallet.CreateSignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: auth.AUTH_PROTOCOL_ID},
			KeyID:      messageNonce + " " + initialResponse.Nonce,
			Counterparty: wallet.Counterparty{
				Type: wallet.CounterpartyTypeOther, Counterparty: initialResponse.IdentityKey,
			},
		},
		Data: []byte("null"),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	forged := &auth.AuthMessage{
		Version: auth.AUTH_VERSION, MessageType: auth.MessageTypeCertificateResponse,
		IdentityKey: member.PubKey(), Nonce: messageNonce, InitialNonce: initial.InitialNonce,
		YourNonce: initialResponse.Nonce, Signature: signed.Signature.Serialize(),
	}
	forgedBody, err := json.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	forgedResponse := postBRC31RawHandshake(target.server.Handler(), string(forgedBody), "", "198.51.100.72:1234")
	if forgedResponse.Code == http.StatusOK {
		t.Fatalf("certificate response signed by %s for the claimed member answered 200", attacker.PubKey().ToDERHex())
	}
	if target.server.brc31Sessions.isProvenMember(initialResponse.Nonce, member.PubKey().ToDERHex()) {
		t.Fatal("forged certificate response created member proof")
	}
}

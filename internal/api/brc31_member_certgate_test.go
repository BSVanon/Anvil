package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/auth"
)

func memberCertFetch(peer *auth.Peer, path string, payload any) (int, string, error) {
	body, _ := json.Marshal(payload)
	response, err := requestWithCertificatePeer(context.Background(), peer, path, string(body))
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	raw, readErr := io.ReadAll(response.Body)
	return response.StatusCode, string(raw), readErr
}

func TestAllowedMemberBypassesUnrelatedCertificateSessionGateOnly(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, memberHex, memberWallet := newKeyWallet(t)
	other, _, _ := newKeyWallet(t)
	gate := apiCertificateGate(t, other)

	messages, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = messages.Close() })
	homes := messaging.NewPrivateHomeStore(messages, messaging.PrivateHomeOptions{MaxMembers: 5, MaxTTL: 3600, AllowedHomes: []string{nodeHex}})
	registrar := gateway.NewRegistrar(
		filepath.Join(t.TempDir(), "operator-sites"), filepath.Join(t.TempDir(), "registered-sites"), "member-cert.invalid", gate, nil,
	)
	protected := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"member":true}`) })
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex, MsgStore: messages, BRC31CertificateWait: 20 * time.Millisecond,
		CertificateGate: CertificateAdmission{Gate: gate, RequireSender: true, Registration: registrar},
		MessagingPolicy: MessagingPolicy{PrivateHomes: homes},
		MemberGASP:      MemberGASPConfig{SyncResponse: protected, ForeignNode: protected, AllowedPeers: []string{memberHex}},
	})
	t.Cleanup(srv.Close)
	transport := newCertificateHTTPTransport(t, newPipeHTTPClient(t, srv.Handler()))
	peer := auth.NewPeer(&auth.PeerOptions{Wallet: memberWallet, Transport: transport})

	status, body, err := memberCertFetch(peer, "/member/requestSyncResponse", map[string]any{"version": 1})
	if err != nil || status != http.StatusOK || body != `{"member":true}` {
		t.Fatalf("allowlisted member without certificate = %d %q, err=%v", status, body, err)
	}
	for _, test := range []struct {
		name    string
		path    string
		payload any
		code    string
	}{
		{"message send", "/sendMessage", map[string]string{"recipient": nodeHex, "messageBox": "box", "body": "hello"}, "ERR_SENDER_CERTIFICATE_REQUIRED"},
		{"site registration", "/gateway/sites", map[string]string{"domain": "member.example"}, "ERR_CERTIFICATE_REQUIRED"},
		{"private home", "/messages/home", map[string]any{"claim": map[string]any{}}, "ERR_CERTIFICATE_REQUIRED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			gotStatus, gotBody, fetchErr := memberCertFetch(peer, test.path, test.payload)
			if fetchErr == nil || gotStatus != 0 || gotBody != "" || !strings.Contains(fetchErr.Error(), "missing version header") {
				t.Fatalf("certificate-pending base refusal = %d %q, err=%v", gotStatus, gotBody, fetchErr)
			}
		})
	}

	_, _, outsiderWallet := newKeyWallet(t)
	outsiderTransport := newCertificateHTTPTransport(t, newPipeHTTPClient(t, srv.Handler()))
	outsider := auth.NewPeer(&auth.PeerOptions{Wallet: outsiderWallet, Transport: outsiderTransport})
	outsiderStatus, _, outsiderErr := memberCertFetch(outsider, "/member/requestSyncResponse", map[string]any{"version": 1})
	if outsiderErr == nil && outsiderStatus == http.StatusOK {
		t.Fatal("unlisted identity reached member route")
	}
}

func TestMemberSessionManagerScopesProvenAuthenticationToMemberView(t *testing.T) {
	memberKey, memberHex, _ := newKeyWallet(t)
	manager := newBRC31SessionManager(time.Hour, 10)
	manager.setAllowedMembers([]string{"  " + strings.ToUpper(memberHex) + "  "})
	t.Cleanup(manager.Close)
	session := &auth.PeerSession{SessionNonce: "member", PeerIdentityKey: memberKey.PubKey()}
	if err := manager.AddSession(session); err != nil {
		t.Fatal(err)
	}
	if session.IsAuthenticated {
		t.Fatal("unsigned AddSession authenticated an allowlisted member")
	}
	memberView := brc31MemberSessionManager{sessions: manager}
	if got, err := memberView.GetSession("member"); err != nil || got.IsAuthenticated {
		t.Fatalf("member view before key proof = %+v, %v", got, err)
	}
	if !manager.proveAllowedMember("member", memberHex) {
		t.Fatal("signed member proof was not recorded")
	}
	got, err := memberView.GetSession("member")
	if err != nil || !got.IsAuthenticated {
		t.Fatalf("member view after key proof = %+v, %v", got, err)
	}
	if shared, err := manager.GetSession("member"); err != nil || shared.IsAuthenticated {
		t.Fatalf("shared certificate session was widened = %+v, %v", shared, err)
	}
	memberView.UpdateSession(got)
	if shared, err := manager.GetSession("member"); err != nil || shared.IsAuthenticated {
		t.Fatalf("member update leaked authentication = %+v, %v", shared, err)
	}
	outsider, _, _ := newKeyWallet(t)
	other := &auth.PeerSession{SessionNonce: "outsider", PeerIdentityKey: outsider.PubKey()}
	if err := manager.AddSession(other); err != nil {
		t.Fatal(err)
	}
	if other.IsAuthenticated {
		t.Fatal("unlisted session was authenticated")
	}
}

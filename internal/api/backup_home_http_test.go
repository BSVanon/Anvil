package api

import (
	"net/http"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBackupHomeClaimResponseExplainsClosedPublicRestriction(t *testing.T) {
	member, _, memberWallet := newKeyWallet(t)
	_, homeID, _ := newKeyWallet(t)
	server, _ := privateHomeHTTPServer(t, CertificateAdmission{}, []string{homeID})
	server.messagingPolicy.PrivateHomeRestricted = func([]string) []string { return []string{homeID} }
	client := newPipeHTTPClient(t, server.Handler())
	claim := signedHTTPPrivateHome(t, member, []string{homeID}, time.Now().UnixMilli())
	code, body := authPrivateHome(t, memberWallet, client, http.MethodPost, "http://anvil.test/messages/home", map[string]any{"claim": claim})
	if code != http.StatusOK {
		t.Fatalf("claim = %d, %#v", code, body)
	}
	route, ok := body["recordRoute"].(map[string]any)
	if !ok || route["closedToPublic"] != true || route["mode"] != "named_homes" {
		t.Fatalf("record route = %#v", body["recordRoute"])
	}
}

func TestBackupHomePeerCapDoesNotRefuseClaimSubmit(t *testing.T) {
	member, _, memberWallet := newKeyWallet(t)
	_, peerAID, _ := newKeyWallet(t)
	_, peerBID, _ := newKeyWallet(t)
	var nodeID string
	server, _ := buildTestServerBRC31(t, func(wallet.Interface) CertificateAdmission { return CertificateAdmission{} }, func(store *messaging.Store, node string) MessagingPolicy {
		nodeID = node
		registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
			MaxMembers: 10, MaxTTL: 3600, AllowAnyHome: true,
			OwnIdentity: node,
		})
		return MessagingPolicy{PrivateHomes: registry, Home: messaging.NewPrivateHomeResolver(registry, node, messaging.AlwaysUnadvertised)}
	})
	client := newPipeHTTPClient(t, server.Handler())
	homes := []string{nodeID, peerAID, peerBID}
	sort.Strings(homes)
	claim := signedHTTPPrivateHome(t, member, homes, time.Now().UnixMilli())
	code, body := authPrivateHome(t, memberWallet, client, http.MethodPost, "http://anvil.test/messages/home", map[string]any{"claim": claim})
	if code != http.StatusOK {
		t.Fatalf("over-cap claim = %d, %#v", code, body)
	}
}

func TestBackupHomeNewOwnerAllowanceReturns429ButExistingOwnerUpdates(t *testing.T) {
	first, _, firstWallet := newKeyWallet(t)
	second, _, secondWallet := newKeyWallet(t)
	_, peerID, _ := newKeyWallet(t)
	var nodeID string
	server, _ := buildTestServerBRC31(t, func(wallet.Interface) CertificateAdmission { return CertificateAdmission{} }, func(store *messaging.Store, node string) MessagingPolicy {
		nodeID = node
		registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
			MaxMembers: 10, MaxTTL: 3600, AllowAnyHome: true, OwnIdentity: node,
		})
		return MessagingPolicy{
			PrivateHomes: registry, Home: messaging.NewPrivateHomeResolver(registry, node, messaging.AlwaysUnadvertised),
			BackupHomeNewOwnersPerHour: 1,
		}
	})
	client := newPipeHTTPClient(t, server.Handler())
	transport := client.Transport
	var retryAfter string
	client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		response, err := transport.RoundTrip(request)
		if response != nil && response.StatusCode == http.StatusTooManyRequests {
			retryAfter = response.Header.Get("Retry-After")
		}
		return response, err
	})
	homes := []string{nodeID, peerID}
	sort.Strings(homes)
	issuedAt := time.Now().UnixMilli()
	firstClaim := signedHTTPPrivateHome(t, first, homes, issuedAt)
	if code, body := authPrivateHome(t, firstWallet, client, http.MethodPost, "http://anvil.test/messages/home", map[string]any{"claim": firstClaim}); code != http.StatusOK {
		t.Fatalf("first owner = %d, %#v", code, body)
	}
	secondClaim := signedHTTPPrivateHome(t, second, homes, issuedAt+1)
	code, body := authPrivateHome(t, secondWallet, client, http.MethodPost, "http://anvil.test/messages/home", map[string]any{"claim": secondClaim})
	if code != http.StatusTooManyRequests || body["code"] != "ERR_BACKUP_HOME_NEW_OWNER_LIMIT" {
		t.Fatalf("second owner = %d, %#v", code, body)
	}
	if retryAfter == "" {
		t.Fatal("second owner response has no Retry-After")
	}
	updated := signedHTTPPrivateHome(t, first, homes, issuedAt+2)
	if code, body := authPrivateHome(t, firstWallet, client, http.MethodPost, "http://anvil.test/messages/home", map[string]any{"claim": updated}); code != http.StatusOK {
		t.Fatalf("existing owner update = %d, %#v", code, body)
	}
}

func TestBackupHomeReadReportsOnlyOwnerCoHomeStatus(t *testing.T) {
	member, _, memberWallet := newKeyWallet(t)
	_, peerID, _ := newKeyWallet(t)
	var nodeID string
	server, _ := buildTestServerBRC31(t, func(wallet.Interface) CertificateAdmission { return CertificateAdmission{} }, func(store *messaging.Store, node string) MessagingPolicy {
		nodeID = node
		registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
			MaxMembers: 10, MaxTTL: 3600, AllowAnyHome: true, OwnIdentity: node,
		})
		return MessagingPolicy{
			PrivateHomes: registry, Home: messaging.NewPrivateHomeResolver(registry, node, messaging.AlwaysUnadvertised),
			PrivateHomeStatus: func(homes []string) map[string]string {
				return map[string]string{homes[1]: "waiting"}
			},
		}
	})
	client := newPipeHTTPClient(t, server.Handler())
	homes := []string{nodeID, peerID}
	sort.Strings(homes)
	claim := signedHTTPPrivateHome(t, member, homes, time.Now().UnixMilli())
	if code, body := authPrivateHome(t, memberWallet, client, http.MethodPost, "http://anvil.test/messages/home", map[string]any{"claim": claim}); code != http.StatusOK {
		t.Fatalf("claim = %d, %#v", code, body)
	}
	code, body := authPrivateHome(t, memberWallet, client, http.MethodGet, "http://anvil.test/messages/home", nil)
	status, ok := body["homeStatus"].(map[string]any)
	if code != http.StatusOK || !ok || len(status) != 1 {
		t.Fatalf("home status = %d, %#v", code, body)
	}
}

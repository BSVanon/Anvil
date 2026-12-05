package api

import (
	"net/http"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBackupHomeAllowanceClosedAndOpen(t *testing.T) {
	for _, tc := range []struct {
		name       string
		limit      int
		wantOK     int
		wantStatus int
	}{
		{name: "closed", limit: 0, wantOK: 25, wantStatus: http.StatusOK},
		{name: "open", limit: 20, wantOK: 20, wantStatus: http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, peerID, _ := newKeyWallet(t)
			var nodeID string
			server, _ := buildTestServerBRC31(t, func(wallet.Interface) CertificateAdmission {
				return CertificateAdmission{}
			}, func(store *messaging.Store, node string) MessagingPolicy {
				nodeID = node
				registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
					MaxMembers: 30, MaxTTL: 3600, AllowAnyHome: true, OwnIdentity: node,
				})
				return MessagingPolicy{
					PrivateHomes:               registry,
					Home:                       messaging.NewPrivateHomeResolver(registry, node, messaging.AlwaysUnadvertised),
					BackupHomeNewOwnersPerHour: tc.limit,
				}
			})
			server.messageboxLimiter.rate = 1_000_000
			server.messageboxLimiter.burst = 1_000_000
			client := newPipeHTTPClient(t, server.Handler())
			transport := client.Transport
			retryAfter := ""
			client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				response, err := transport.RoundTrip(request)
				if response != nil {
					retryAfter = response.Header.Get("Retry-After")
				}
				return response, err
			})
			homes := []string{nodeID, peerID}
			sort.Strings(homes)
			for i := 0; i < 25; i++ {
				member, _, memberWallet := newKeyWallet(t)
				claim := signedHTTPPrivateHome(t, member, homes, time.Now().UnixMilli()+int64(i))
				code, body := authPrivateHome(t, memberWallet, client, http.MethodPost, "http://anvil.test/messages/home", map[string]any{"claim": claim})
				if i < tc.wantOK {
					if code != http.StatusOK {
						t.Fatalf("owner %d = %d, %#v", i+1, code, body)
					}
					continue
				}
				if code != tc.wantStatus || body["code"] != "ERR_BACKUP_HOME_NEW_OWNER_LIMIT" {
					t.Fatalf("owner %d = %d, %#v", i+1, code, body)
				}
				if retryAfter == "" {
					t.Fatal("limited response has no Retry-After")
				}
				break
			}
		})
	}
}

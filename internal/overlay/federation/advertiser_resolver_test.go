package federation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestStockLookupResolverFindsSelectedSLAPAdvertisement(t *testing.T) {
	const nodeURL = "https://node.invalid"
	lock, err := admintoken.NewOverlayAdminToken(newStubWallet(t)).Lock(context.Background(), overlay.ProtocolSLAP, nodeURL, "ls_uhrp")
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: lock})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	body, err := beef.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/lookup" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		var question lookup.LookupQuestion
		if err := json.NewDecoder(r.Body).Decode(&question); err != nil {
			t.Fatal(err)
		}
		if question.Service != "ls_slap" {
			t.Fatalf("service = %q", question.Service)
		}
		_ = json.NewEncoder(w).Encode(&lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{{Beef: body, OutputIndex: 0}}})
	}))
	defer tracker.Close()
	resolver := lookup.NewLookupResolver(&lookup.LookupResolver{SLAPTrackers: []string{tracker.URL}, NetworkPreset: overlay.NetworkMainnet})
	hosts, err := resolver.FindCompetentHosts(context.Background(), "ls_uhrp")
	if err != nil || len(hosts) != 1 || hosts[0] != nodeURL {
		t.Fatalf("hosts = %v, err = %v", hosts, err)
	}
}

func TestFindAllAdvertisementsNeverSelectsForeignIdentity(t *testing.T) {
	db := newTestDB(t)
	ship, slap := NewSHIPStorage(db), NewSLAPStorage(db)
	own, ownWallet := advertisementOutputIdentity(t)
	foreign, _ := advertisementOutputIdentity(t)
	const domain = "https://node.invalid"
	if err := slap.StoreSLAPRecord(context.Background(), advertisementOutputTxid(0xa1), 0, own, domain, "ls_uhrp"); err != nil {
		t.Fatal(err)
	}
	if err := slap.StoreSLAPRecord(context.Background(), advertisementOutputTxid(0xa2), 0, foreign, domain, "ls_other"); err != nil {
		t.Fatal(err)
	}
	adv := &Advertiser{Wallet: ownWallet, HostingURL: domain, SHIPStore: ship, SLAPStore: slap}
	ads, err := adv.FindAllAdvertisements(overlay.ProtocolSLAP)
	if err != nil || len(ads) != 1 || ads[0].IdentityKey != own || ads[0].TopicOrService != "ls_uhrp" {
		t.Fatalf("ads = %#v, err = %v", ads, err)
	}
}

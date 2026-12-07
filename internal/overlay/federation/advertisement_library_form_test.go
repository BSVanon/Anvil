package federation

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/slap"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
)

// TestLibraryAdmittedAdvertsAreFoundAndHydrated admits real adverts through the
// library's lookup services, so the records are stored in the library's own
// txid form, then checks that the outputs and the hydrated adverts resolve to
// the real outpoints.
func TestLibraryAdmittedAdvertsAreFoundAndHydrated(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	store := anvilstorage.New(db)
	if err := store.InitializeProvenance(ctx, true); err != nil {
		t.Fatal(err)
	}
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pw, err := wallet.NewWallet(priv)
	if err != nil {
		t.Fatal(err)
	}
	const domain = "https://anvil-a.test"
	shipStore, slapStore := NewSHIPStorage(db), NewSLAPStorage(db)
	adv := &Advertiser{
		Wallet:       &nonceWallet{e2eAdWallet: &e2eAdWallet{pw: pw}, withParent: true},
		HostingURL:   domain,
		SHIPStore:    shipStore,
		SLAPStore:    slapStore,
		AnvilStorage: store,
	}
	tagged, err := adv.CreateAdvertisements([]*oa.AdvertisementData{
		{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_uhrp"},
		{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: "ls_uhrp"},
	})
	if err != nil {
		t.Fatal(err)
	}
	beef, tx, _, err := transaction.ParseBeef(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	txid := tx.TxID()
	// The engine stores the advert's outputs, then tells the lookup services.
	ingress := provenance.WithIngress(ctx, provenance.IngressMember)
	if err := store.InsertOutputs(ingress, "tm_ship", txid, []uint32{0}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(ingress, "tm_slap", txid, []uint32{1}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	shipLookup, slapLookup := ship.NewLookupService(shipStore), slap.NewLookupService(slapStore)
	if err := shipLookup.OutputAdmittedByTopic(ctx, &engine.OutputAdmittedByTopic{Topic: "tm_ship", OutputIndex: 0, AtomicBEEF: tagged.Beef}); err != nil {
		t.Fatal(err)
	}
	if err := slapLookup.OutputAdmittedByTopic(ctx, &engine.OutputAdmittedByTopic{Topic: "tm_slap", OutputIndex: 1, AtomicBEEF: tagged.Beef}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		protocol overlay.Protocol
		topic    string
		index    uint32
	}{{overlay.ProtocolSHIP, "tm_ship", 0}, {overlay.ProtocolSLAP, "tm_slap", 1}} {
		outputs, err := adv.FindAllAdvertisementOutputs(tc.protocol)
		if err != nil || len(outputs) != 1 {
			t.Fatalf("%s outputs = %+v, %v", tc.protocol, outputs, err)
		}
		got := outputs[0]
		if got.Topic != tc.topic || got.Outpoint.Txid != *txid || got.Outpoint.Index != tc.index {
			t.Fatalf("%s output = %+v, want %s:%d", tc.protocol, got, txid, tc.index)
		}
		if got.LockingScript == nil || !got.LockingScript.Equals(tx.Outputs[tc.index].LockingScript) {
			t.Fatalf("%s locking script = %v", tc.protocol, got.LockingScript)
		}
		ads, err := adv.FindAllAdvertisements(tc.protocol)
		if err != nil || len(ads) != 1 {
			t.Fatalf("%s adverts = %+v, %v", tc.protocol, ads, err)
		}
		if len(ads[0].Beef) == 0 {
			t.Fatalf("%s advert was not hydrated with its BEEF", tc.protocol)
		}
		// The BEEF must be the advert's own transaction, not just some bytes.
		hydrated, _, subject, err := transaction.ParseBeef(ads[0].Beef)
		if err != nil || hydrated == nil || len(hydrated.Transactions) < 2 {
			t.Fatalf("%s hydrated BEEF should hold the advert and its parent: %v, %v", tc.protocol, hydrated, err)
		}
		if subject == nil || !subject.IsEqual(txid) {
			t.Fatalf("%s hydrated BEEF subject = %v, %v, want %s", tc.protocol, subject, err, txid)
		}
	}
}

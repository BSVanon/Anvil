package main

import (
	"context"
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

// TestReconcileSkipsOrphanAdvertRecordAndStillPublishesTheLiveOne plants a
// lookup record whose output is gone next to a live advert: the pass succeeds,
// the live advert is made public and the duplicate count is refreshed.
func TestReconcileSkipsOrphanAdvertRecordAndStillPublishesTheLiveOne(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pw, err := wallet.NewWallet(key)
	if err != nil {
		t.Fatal(err)
	}
	const domain = "https://node.example"
	ship, slap := federation.NewSHIPStorage(db), federation.NewSLAPStorage(db)
	live, orphan := reconcileOutpoint(0xe1), reconcileOutpoint(0xe2)
	identity := hex.EncodeToString(key.PubKey().Compressed())
	if err := store.InsertOutputs(provenance.WithIngress(context.Background(), provenance.IngressMember), "tm_ship", &live.Txid, []uint32{live.Index}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{libraryRecordTxid(&live.Txid), libraryRecordTxid(&orphan.Txid)} {
		if err := ship.StoreSHIPRecord(context.Background(), op, 0, identity, domain, "tm_alpha"); err != nil {
			t.Fatal(err)
		}
	}

	state := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	state.SetDuplicateAdverts(7)
	adv := federation.NewAdvertiser(identityWallet{pw: pw}, domain, ship, slap, store)
	eng := &engine.Engine{Storage: store, Advertiser: adv}
	if err := reconcilePublicAdvertisements(context.Background(), eng, state); err != nil {
		t.Fatalf("an orphan record stopped the reconcile: %v", err)
	}

	publicCtx := provenance.WithRequester(context.Background(), provenance.RequesterPublic)
	listed, err := store.FindUTXOsForTopic(publicCtx, "tm_ship", 0, 0, false)
	if err != nil || len(listed) != 1 || listed[0].Outpoint != *live {
		t.Fatalf("public SHIP listing = %+v, %v", listed, err)
	}
	if got := state.Snapshot().DuplicateAdverts; got != 0 {
		t.Fatalf("duplicate count was not refreshed: %d", got)
	}
}

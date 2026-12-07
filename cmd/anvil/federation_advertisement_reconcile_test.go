package main

import (
	"context"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

type reconcileAdvertiser struct {
	outputs map[overlay.Protocol][]federation.AdvertisementOutput
	parser  *federation.Advertiser
}

func (a reconcileAdvertiser) FindAllAdvertisements(protocol overlay.Protocol) ([]*advertiser.Advertisement, error) {
	outputs := a.outputs[protocol]
	ads := make([]*advertiser.Advertisement, len(outputs))
	for i, output := range outputs {
		ads[i] = &advertiser.Advertisement{Protocol: protocol, OutputIndex: output.Outpoint.Index}
	}
	return ads, nil
}

func (a reconcileAdvertiser) FindAllAdvertisementOutputs(protocol overlay.Protocol) ([]federation.AdvertisementOutput, error) {
	return a.outputs[protocol], nil
}

func (reconcileAdvertiser) CreateAdvertisements([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	return overlay.TaggedBEEF{}, nil
}

func (reconcileAdvertiser) RevokeAdvertisements([]*advertiser.Advertisement) (overlay.TaggedBEEF, error) {
	return overlay.TaggedBEEF{}, nil
}

func (a reconcileAdvertiser) ParseAdvertisement(lock *script.Script) (*advertiser.Advertisement, error) {
	if a.parser == nil {
		return nil, nil
	}
	return a.parser.ParseAdvertisement(lock)
}

func TestReconcilePublicAdvertisementsOnlyPublishesOwnCurrentAds(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}

	ownSHIP := reconcileOutpoint(0xa1)
	ownSLAP := reconcileOutpoint(0xa2)
	other := reconcileOutpoint(0xa3)
	for _, item := range []struct {
		topic string
		op    *transaction.Outpoint
	}{
		{topic: "tm_ship", op: ownSHIP},
		{topic: "tm_slap", op: ownSLAP},
		{topic: "tm_ship", op: other},
	} {
		if err := store.InsertOutputs(provenance.WithIngress(context.Background(), provenance.IngressMember), item.topic, &item.op.Txid, []uint32{item.op.Index}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	adv := reconcileAdvertiser{outputs: map[overlay.Protocol][]federation.AdvertisementOutput{
		overlay.ProtocolSHIP: {{Topic: "tm_ship", Outpoint: *ownSHIP}},
		overlay.ProtocolSLAP: {{Topic: "tm_slap", Outpoint: *ownSLAP}},
	}}
	eng := &engine.Engine{Storage: store, Advertiser: adv}
	if err := reconcilePublicAdvertisements(context.Background(), eng); err != nil {
		t.Fatal(err)
	}

	publicCtx := provenance.WithRequester(context.Background(), provenance.RequesterPublic)
	ship, err := store.FindUTXOsForTopic(publicCtx, "tm_ship", 0, 0, false)
	if err != nil || len(ship) != 1 || ship[0].Outpoint != *ownSHIP {
		t.Fatalf("public SHIP listing = %+v, %v", ship, err)
	}
	slap, err := store.FindUTXOsForTopic(publicCtx, "tm_slap", 0, 0, false)
	if err != nil || len(slap) != 1 || slap[0].Outpoint != *ownSLAP {
		t.Fatalf("public SLAP listing = %+v, %v", slap, err)
	}
	if _, err := store.FindOutput(publicCtx, other, &[]string{"tm_ship"}[0], nil, false); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("unrelated protected output = %v", err)
	}
}

func reconcileOutpoint(seed byte) *transaction.Outpoint {
	var txid chainhash.Hash
	for i := range txid {
		txid[i] = seed
	}
	return &transaction.Outpoint{Txid: txid, Index: 0}
}

// identityWallet answers only the identity-key request the advertiser makes.
type identityWallet struct {
	wallet.Interface
	pw *wallet.Wallet
}

func (w identityWallet) GetPublicKey(ctx context.Context, args wallet.GetPublicKeyArgs, originator string) (*wallet.GetPublicKeyResult, error) {
	return w.pw.GetPublicKey(ctx, args, originator)
}

// TestReconcileKeepsAnotherIdentitysSameDomainAdProtected runs the real
// advertiser: a protected tm_ship output signed by another identity that names
// this node's domain stays off the public listing; this node's own is listed.
func TestReconcileKeepsAnotherIdentitysSameDomainAdProtected(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := anvilstorage.New(db)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	ownKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	foreignKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pw, err := wallet.NewWallet(ownKey)
	if err != nil {
		t.Fatal(err)
	}
	const domain = "https://node.example"
	ship, slap := federation.NewSHIPStorage(db), federation.NewSLAPStorage(db)
	own, foreign := reconcileOutpoint(0xc1), reconcileOutpoint(0xc2)
	for _, item := range []struct {
		op  *transaction.Outpoint
		key *ec.PrivateKey
	}{{own, ownKey}, {foreign, foreignKey}} {
		if err := store.InsertOutputs(provenance.WithIngress(context.Background(), provenance.IngressMember), "tm_ship", &item.op.Txid, []uint32{item.op.Index}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		identity := hex.EncodeToString(item.key.PubKey().Compressed())
		if err := ship.StoreSHIPRecord(context.Background(), libraryRecordTxid(&item.op.Txid), int(item.op.Index), identity, domain, "tm_alpha"); err != nil {
			t.Fatal(err)
		}
	}

	adv := federation.NewAdvertiser(identityWallet{pw: pw}, domain, ship, slap, store)
	eng := &engine.Engine{Storage: store, Advertiser: adv}
	if err := reconcilePublicAdvertisements(context.Background(), eng); err != nil {
		t.Fatal(err)
	}

	publicCtx := provenance.WithRequester(context.Background(), provenance.RequesterPublic)
	listed, err := store.FindUTXOsForTopic(publicCtx, "tm_ship", 0, 0, false)
	if err != nil || len(listed) != 1 || listed[0].Outpoint != *own {
		t.Fatalf("public SHIP listing = %+v, %v", listed, err)
	}
	if _, err := store.FindOutput(publicCtx, foreign, &[]string{"tm_ship"}[0], nil, false); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("another identity's same-domain ad = %v", err)
	}
}

// secondCallFailsWallet answers the first identity request and fails every
// later one.
type secondCallFailsWallet struct {
	identityWallet
	calls *int
}

func (w secondCallFailsWallet) GetPublicKey(ctx context.Context, args wallet.GetPublicKeyArgs, originator string) (*wallet.GetPublicKeyResult, error) {
	*w.calls++
	if *w.calls > 1 {
		return nil, errors.New("wallet unavailable")
	}
	return w.identityWallet.GetPublicKey(ctx, args, originator)
}

// TestReconcileWalletErrorPublishesNothing fails the wallet between the SHIP
// and SLAP lookups: the reconcile returns the error and this node's own
// protected SHIP advertisement stays off the public listing.
func TestReconcileWalletErrorPublishesNothing(t *testing.T) {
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
	own := reconcileOutpoint(0xd1)
	if err := store.InsertOutputs(provenance.WithIngress(context.Background(), provenance.IngressMember), "tm_ship", &own.Txid, []uint32{own.Index}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := ship.StoreSHIPRecord(context.Background(), libraryRecordTxid(&own.Txid), int(own.Index), hex.EncodeToString(key.PubKey().Compressed()), domain, "tm_alpha"); err != nil {
		t.Fatal(err)
	}

	calls := 0
	adv := federation.NewAdvertiser(secondCallFailsWallet{identityWallet: identityWallet{pw: pw}, calls: &calls}, domain, ship, slap, store)
	eng := &engine.Engine{Storage: store, Advertiser: adv}
	if err := reconcilePublicAdvertisements(context.Background(), eng); err == nil {
		t.Fatal("reconcile succeeded with a failing wallet")
	}
	publicCtx := provenance.WithRequester(context.Background(), provenance.RequesterPublic)
	if _, err := store.FindOutput(publicCtx, own, &[]string{"tm_ship"}[0], nil, false); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("own SHIP ad after a wallet error = %v", err)
	}
}

// libraryRecordTxid is the txid form the SHIP/SLAP lookup libraries store in a
// record: the hash bytes in memory order, not the display order.
func libraryRecordTxid(txid *chainhash.Hash) string {
	return hex.EncodeToString(txid[:])
}

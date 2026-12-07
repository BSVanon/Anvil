package federation

import (
	"context"
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestFindAllAdvertisementOutputsReturnsOutpointsAndStorageTopics(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ship, slap := NewSHIPStorage(db), NewSLAPStorage(db)
	const ownDomain = "https://node.example"
	own, ownWallet := advertisementOutputIdentity(t)
	foreign, _ := advertisementOutputIdentity(t)
	shipTxid := advertisementOutputTxid(0xb1)
	slapTxid := advertisementOutputTxid(0xb2)
	if err := ship.StoreSHIPRecord(context.Background(), shipTxid, 2, own, ownDomain, "tm_alpha"); err != nil {
		t.Fatal(err)
	}
	if err := ship.StoreSHIPRecord(context.Background(), advertisementOutputTxid(0xb3), 3, own, "https://other.example", "tm_beta"); err != nil {
		t.Fatal(err)
	}
	// Another identity's tokens that name this node's domain are not this node's.
	if err := ship.StoreSHIPRecord(context.Background(), advertisementOutputTxid(0xb4), 5, foreign, ownDomain, "tm_alpha"); err != nil {
		t.Fatal(err)
	}
	if err := slap.StoreSLAPRecord(context.Background(), slapTxid, 4, own, ownDomain, "ls_alpha"); err != nil {
		t.Fatal(err)
	}
	if err := slap.StoreSLAPRecord(context.Background(), advertisementOutputTxid(0xb5), 6, foreign, ownDomain, "ls_alpha"); err != nil {
		t.Fatal(err)
	}

	adv := &Advertiser{Wallet: ownWallet, HostingURL: ownDomain, SHIPStore: ship, SLAPStore: slap}
	shipOutputs, err := adv.FindAllAdvertisementOutputs(overlay.ProtocolSHIP)
	if err != nil || len(shipOutputs) != 1 {
		t.Fatalf("SHIP outputs = %+v, %v", shipOutputs, err)
	}
	if shipOutputs[0].Topic != "tm_ship" || shipOutputs[0].Outpoint.Txid.String() != shipTxid || shipOutputs[0].Outpoint.Index != 2 {
		t.Fatalf("SHIP output = %+v", shipOutputs[0])
	}
	slapOutputs, err := adv.FindAllAdvertisementOutputs(overlay.ProtocolSLAP)
	if err != nil || len(slapOutputs) != 1 {
		t.Fatalf("SLAP outputs = %+v, %v", slapOutputs, err)
	}
	if slapOutputs[0].Topic != "tm_slap" || slapOutputs[0].Outpoint.Txid.String() != slapTxid || slapOutputs[0].Outpoint.Index != 4 {
		t.Fatalf("SLAP output = %+v", slapOutputs[0])
	}
}

func TestFindAllAdvertisementOutputsNeedsTheWalletIdentity(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	adv := &Advertiser{HostingURL: "https://node.example", SHIPStore: NewSHIPStorage(db), SLAPStore: NewSLAPStorage(db)}
	if outputs, err := adv.FindAllAdvertisementOutputs(overlay.ProtocolSHIP); err == nil {
		t.Fatalf("outputs without a wallet identity = %+v", outputs)
	}
}

// advertisementOutputIdentity returns an identity key in the form the
// canonical lookups store, and a wallet whose identity it is.
func advertisementOutputIdentity(t *testing.T) (string, wallet.Interface) {
	t.Helper()
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pw, err := wallet.NewWallet(priv)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(priv.PubKey().Compressed()), &protoWalletAdapter{pw: pw}
}

// advertisementOutputTxid returns a txid in the form the lookup libraries store
// in a record: the hash bytes in memory order. The bytes are uniform, so the
// form reads the same in display order.
func advertisementOutputTxid(seed byte) string {
	var txid chainhash.Hash
	for i := range txid {
		txid[i] = seed
	}
	return libraryRecordTxid(&txid)
}

// libraryRecordTxid is the txid form the SHIP/SLAP lookup libraries store in a
// record: the hash bytes in memory order, not the display order.
func libraryRecordTxid(txid *chainhash.Hash) string {
	return hex.EncodeToString(txid[:])
}

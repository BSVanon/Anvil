package main

import (
	"bytes"
	"encoding/hex"
	"log/slog"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/syndtr/goleveldb/leveldb"
)

func addOrphanAdvert(t *testing.T, adv *federation.Advertiser, outpoint transaction.Outpoint) {
	t.Helper()
	pub, err := adv.Wallet.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := adv.SHIPStore.StoreSHIPRecord(t.Context(), libraryRecordTxid(&outpoint.Txid), int(outpoint.Index),
		hex.EncodeToString(pub.PublicKey.Compressed()), adv.HostingURL, "tm_alpha"); err != nil {
		t.Fatal(err)
	}
}

func TestChosenPublicationReplacesOrphanAdvert(t *testing.T) {
	adv := newAdvertSeed(t).node("https://node.example", nil)
	addOrphanAdvert(t, adv, *reconcileOutpoint(0xe3))
	create, revoke, err := chosenAdvertisementChanges(adv, overlay.ProtocolSHIP, publicationPlan{ship: []string{"tm_alpha"}})
	if err != nil || len(create) != 1 || len(revoke) != 0 {
		t.Fatalf("create=%v revoke=%v err=%v", create, revoke, err)
	}
}

func TestReconcileWarnsOnceForEachOrphan(t *testing.T) {
	adv := newAdvertSeed(t).node("https://node.example", nil)
	var logs bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(original) })
	for _, marker := range []byte{0xe3, 0xe4} {
		addOrphanAdvert(t, adv, *reconcileOutpoint(marker))
		for i := 0; i < 2; i++ {
			if _, err := adv.FindAllAdvertisementOutputs(overlay.ProtocolSHIP); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := strings.Count(logs.String(), "level=WARN"); got != 2 {
		t.Fatalf("got %d warnings for two distinct orphans: %s", got, logs.String())
	}
}

func TestReconcileSkipsMissingVoutInStoredBEEF(t *testing.T) {
	seed := newAdvertSeed(t)
	adv := seed.node("https://node.example", nil)
	live := seed.mint(adv, overlay.ProtocolSHIP, "tm_alpha")
	orphan := transaction.Outpoint{Txid: live.Txid, Index: 7}
	batch := new(leveldb.Batch)
	putLegacyOutput(t, batch, "tm_ship", orphan, submitT3103Score, 0, true)
	if err := seed.db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	addOrphanAdvert(t, adv, orphan)
	eng := seedEngine(adv, adv.HostingURL, []string{"tm_alpha"}, nil)
	eng.Storage = seed.store
	if err := reconcilePublicAdvertisements(t.Context(), eng); err != nil {
		t.Fatalf("missing vout aborted reconcile: %v", err)
	}
	public := provenance.WithRequester(t.Context(), provenance.RequesterPublic)
	outputs, err := seed.store.FindUTXOsForTopic(public, "tm_ship", 0, 0, false)
	if err != nil || len(outputs) != 1 || outputs[0].Outpoint != live {
		t.Fatalf("public outputs = %+v, %v; want only %s", outputs, err, live)
	}
}

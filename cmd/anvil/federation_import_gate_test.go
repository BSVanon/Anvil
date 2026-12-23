package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// importAdmissionFails keeps the imported transaction from local admission.
type importAdmissionFails struct {
	*anvilstorage.Storage
	txid string
}

func (s importAdmissionFails) InsertOutputs(ctx context.Context, topic string, id *chainhash.Hash,
	outputs []uint32, consumed []*transaction.Outpoint, beef *transaction.Beef, ancillary []*chainhash.Hash,
) error {
	if id.String() == s.txid {
		return errors.New("fixture admission failure")
	}
	return s.Storage.InsertOutputs(ctx, topic, id, outputs, consumed, beef, ancillary)
}

// chosenSyncsWithImport runs two chosen syncs for tm_neutral while an import
// keeps failing local admission. It returns the wallet mints they built.
func chosenSyncsWithImport(t *testing.T, decodable bool) (*retentionFixture, *automaticAdverts, int) {
	t.Helper()
	f, a, txid := importLegacyAdvert(t, decodable)
	f.eng.Storage = importAdmissionFails{Storage: f.store, txid: txid}
	f.adv.Automatic = a
	plan, _ := planPublishedTopics(f.eng, []string{"tm_neutral"})
	retaining := retainDeclaredAdverts(limitedAdvertiser{Advertiser: f.adv}, f.root, plan.wants, &f.bootErr)
	trackers := publicationTrackers{ship: []string{"https://tracker.example"}}
	before := f.wallet.mints
	for range 2 {
		// The import's failing admission is reported; it must not stop the mint.
		_ = syncChosenAdvertisements(t.Context(), f.eng, retaining, plan, trackers)
	}
	entries := automaticTestEntries(t, a)
	if len(entries) == 0 || entries[0].Kind != nodepost.LegacyDelivery || entries[0].LocalAdmitted {
		t.Fatalf("the import's admission did not keep failing: %+v", entries)
	}
	return f, a, f.wallet.mints - before
}

func TestReadableImportDoesNotBlockUnrelatedChosenMint(t *testing.T) {
	f, a, mints := chosenSyncsWithImport(t, true)
	if mints != 1 || f.wallet.revokes != 0 {
		t.Fatalf("two chosen syncs built %d mints and %d withdrawals, want exactly one tm_neutral mint", mints, f.wallet.revokes)
	}
	var minted []string
	for _, entry := range automaticTestEntries(t, a) {
		if entry.Kind == nodepost.Mint {
			minted = append(minted, entry.AdvertNames()...)
		}
	}
	if len(minted) != 1 || minted[0] != "tm_neutral" {
		t.Fatalf("journaled mints cover %v, want tm_neutral", minted)
	}
	before := f.wallet.mints
	if _, err := a.Mint(t.Context(), []string{"tm_imported"}, []string{"tm_ship"}, unrelatedMintArgs); !errors.Is(err, nodepost.ErrPending) || f.wallet.mints != before {
		t.Fatalf("the import stopped covering its own name: %v", err)
	}
}

func TestUnreadableImportStillBlocksChosenMint(t *testing.T) {
	f, _, mints := chosenSyncsWithImport(t, false)
	if mints != 0 || f.wallet.revokes != 0 {
		t.Fatalf("an import with unreadable names let %d mints and %d withdrawals through", mints, f.wallet.revokes)
	}
}

// An import whose names can't be read but whose outputs v3.10.1 already
// admitted locally: its advert is in the local store, which the mint gate
// reads, so its name is covered there. One tracker remains for it.
func TestAdmittedUndecodableImportIsCoveredByTheLocalStore(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	tagged, err := f.adv.CreateAdvertisements([]*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_imported"}})
	if err != nil {
		t.Fatal(err)
	}
	tagged.Topics = []string{"tm_ship"}
	if err := advertRevocationSubmitter(f.eng)(t.Context(), tagged); err != nil {
		t.Fatal(err)
	}
	_, _, id, err := transaction.ParseBeef(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	// Recorded for SLAP too, which it has no output for: its names can't be read.
	entries := []publication.Entry{
		{TxID: id.String(), Protocol: string(overlay.ProtocolSHIP), Beef: tagged.Beef, FirstSeen: time.Now(),
			LocalSubmitted: true, RemainingTrackers: []string{"https://tracker.example"}},
		{TxID: id.String(), Protocol: string(overlay.ProtocolSLAP), Beef: tagged.Beef, FirstSeen: time.Now(),
			LocalSubmitted: true, RemainingTrackers: []string{}},
	}
	raw, err := json.Marshal(struct {
		Version int                 `json:"version"`
		Entries []publication.Entry `json:"entries"`
	}{1, entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, publication.FileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	a := f.chosenActions()
	f.adv.Automatic = a
	imported := automaticTestEntries(t, a)
	if len(imported) != 1 || !imported[0].LegacyNamesUnavailable() || !imported[0].LocalAdmitted || len(imported[0].Trackers) != 1 {
		t.Fatalf("fixture import: %+v", imported)
	}
	plan := publicationPlan{ship: []string{"tm_imported", "tm_neutral"}}
	retaining := retainDeclaredAdverts(limitedAdvertiser{Advertiser: f.adv}, f.root, plan.wants, &f.bootErr)
	trackers := publicationTrackers{ship: []string{"https://tracker.example"}}
	before := f.wallet.mints
	for range 2 {
		_ = syncChosenAdvertisements(t.Context(), f.eng, retaining, plan, trackers)
	}
	var minted []string
	for _, entry := range automaticTestEntries(t, a) {
		if entry.Kind == nodepost.Mint {
			minted = append(minted, entry.AdvertNames()...)
		}
	}
	if f.wallet.mints-before != 1 || !slices.Equal(minted, []string{"tm_neutral"}) {
		t.Fatalf("two chosen syncs built %d mints covering %v, want only tm_neutral", f.wallet.mints-before, minted)
	}
	if withdraw, mint := requestUnrelated(t, f, a); !withdraw || !mint {
		t.Fatalf("the admitted import blocked unrelated work: withdrawal built %v, mint built %v", withdraw, mint)
	}
}

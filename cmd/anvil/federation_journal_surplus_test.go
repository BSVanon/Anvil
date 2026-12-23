package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestChosenJournalResumesMixedWithdrawalAfterAdmission(t *testing.T) {
	f := newAdvertAdminFixture(t)
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	funding.addFunding(t, 50_000, true)
	f.eng.ChainTracker = funding.headers
	f.adv.Wallet = funding.wallet.Wallet()
	dir := f.ops.DataDir
	p, verify, _ := newAdvertPosterFixture(t, dir, funding)
	a := openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	f.adv.Automatic = a
	// The mints reach the tracker, so their withdrawal is routed there too.
	trackers := publicationTrackers{ship: []string{"https://tracker.invalid"}}
	a.trackers = trackers
	var delivered []string
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_, _, id, err := transaction.ParseBeef(raw)
		if err != nil || id == nil {
			return nil, errors.New("invalid tracker BEEF")
		}
		delivered = append(delivered, id.String())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(trackerSteak(req)))}, nil
	}))
	const selected, deselected = "tm_example", "tm_slap"
	for _, names := range [][]string{{selected, deselected}, {selected}} {
		var batch []*advertiser.AdvertisementData
		for _, name := range names {
			batch = append(batch, &advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: name})
		}
		tagged, err := f.adv.CreateAdvertisements(batch)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := transaction.NewTransactionFromBEEF(tagged.Beef)
		if err != nil {
			t.Fatal(err)
		}
		funding.mine(t, tx)
		beef, err := tx.AtomicBEEF(false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := funding.proofs.StoreBEEF(beef); err != nil {
			t.Fatal(err)
		}
		if err := p.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := a.retryDelivery(t.Context(), f.eng, nil, newFederationTestLogger()); err != nil {
			t.Fatal(err)
		}
	}
	plan := publicationPlan{ship: []string{selected}}
	if err := os.WriteFile(filepath.Join(dir, "declared-adverts.json"), retentionFix2Record(t, []operations.AdvertNames{}), 0600); err != nil {
		t.Fatal(err)
	}
	var bootErr error
	adv := retainDeclaredAdverts(limitedAdvertiser{Advertiser: f.adv}, dir, plan.wants, &bootErr)
	f.eng.Advertiser = adv
	txs, err := chosenAdvertisementTransactions(adv, plan)
	if err != nil || len(txs) != 1 || txs[0].mint {
		t.Fatalf("expected one combined withdrawal: %d transactions, %v", len(txs), err)
	}
	e := automaticTestEntries(t, a)[0]
	if !slices.Equal(e.Intent.Names, []string{selected, deselected}) || len(e.Intent.Outpoints) != 2 {
		t.Fatal("withdrawal did not reserve both the surplus and the deselected advert")
	}
	// The withdrawal publishes only once it has settled.
	signed, err := transaction.NewTransactionFromBEEF(e.Original.Signed)
	if err != nil {
		t.Fatal(err)
	}
	funding.mine(t, signed)
	settled, err := signed.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := funding.proofs.StoreBEEF(settled); err != nil {
		t.Fatal(err)
	}
	if err := p.Process(t.Context()); err != nil {
		t.Fatal(err)
	}
	fault := errors.New("interrupted after local admission")
	delivery := advertJournalDelivery(f.eng, a.checkDelivery, nil, newFederationTestLogger())
	admit := delivery.Admit
	delivery.Admit = func(ctx context.Context, e nodepost.Entry, c nodepost.Candidate) error {
		if err := admit(ctx, e, c); err != nil {
			return err
		}
		return fault
	}
	if err := p.RetryDelivery(t.Context(), time.Now(), publication.Expiry, delivery); !errors.Is(err, fault) {
		t.Fatalf("failed to stop between local admission and the checkpoint: %v", err)
	}
	p, verify, _ = newAdvertPosterFixture(t, dir, funding)
	a = openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	f.adv.Automatic = a
	before := len(delivered)
	if err := syncChosenAdvertisements(t.Context(), f.eng, adv, plan, trackers); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(delivered[before:], []string{e.Original.TxID}) || len(p.submitted) != 0 {
		t.Fatal("restart dropped the combined withdrawal or built a new transaction")
	}
}

func TestReplacementCleanupRemovesLosingSHIPAndSLAPOutputs(t *testing.T) {
	f := newAdvertAdminFixture(t)
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	f.eng.ChainTracker = funding.headers
	f.adv.Wallet = funding.wallet.Wallet()
	p, verify, _ := newAdvertPosterFixture(t, f.ops.DataDir, funding)
	a := openAutomaticAdverts(f.ops.DataDir, p, funding.wallet, funding.key, verify)
	f.adv.Automatic = a
	data := []*advertiser.AdvertisementData{
		{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_example"},
		{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: "ls_example"},
	}
	if _, err := f.adv.CreateAdvertisements(data); err != nil {
		t.Fatal(err)
	}
	if err := a.retryDelivery(t.Context(), f.eng, nil, newFederationTestLogger()); err != nil {
		t.Fatal(err)
	}
	loser := automaticTestEntries(t, a)[0].Original
	assertCounts := func(want int) {
		t.Helper()
		for _, protocol := range []overlay.Protocol{overlay.ProtocolSHIP, overlay.ProtocolSLAP} {
			ads, err := f.adv.FindAllAdvertisements(protocol)
			if err != nil || len(ads) != want {
				t.Fatalf("%s discovery records = %d, %v; want %d", protocol, len(ads), err, want)
			}
		}
	}
	assertCounts(1)
	for range 2 {
		if err := removeLosingAdvertOutputs(t.Context(), f.eng, loser); err != nil {
			t.Fatal(err)
		}
	}
	assertCounts(0)
}

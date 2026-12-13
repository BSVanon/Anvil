package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// legacyMintFixture is a limitedAdvertiser on the legacy path with counters
// for the daily cap and the wallet create.
type legacyMintFixture struct {
	limited                           limitedAdvertiser
	reserves, commits, rolls, creates int
}

func newLegacyMintFixture(t *testing.T, f *mintFixture) *legacyMintFixture {
	l := &legacyMintFixture{}
	var n uint64
	l.limited = limitedAdvertiser{
		mint:     f.gate,
		reserve:  func(int) bool { l.reserves++; return true },
		commit:   func(int) { l.commits++ },
		rollback: func(int) { l.rolls++ },
		create: func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
			l.creates++
			n++
			tagged, _ := mintBeef(t, n)
			return tagged, nil
		},
	}
	return l
}

func TestLegacyPathGateRefusesBeforeTheDailyCapAndOpensWhenRepairEnds(t *testing.T) {
	f := newMintFixture(t, "")
	l := newLegacyMintFixture(t, f)
	f.repair = true
	if _, err := l.limited.CreateAdvertisements(oneAdvert); !errors.Is(err, errMintGated) {
		t.Fatalf("gated create: %v", err)
	}
	if l.reserves != 0 || l.creates != 0 || l.rolls != 0 {
		t.Fatalf("a gated cycle touched the cap or the wallet: reserves=%d creates=%d rollbacks=%d", l.reserves, l.creates, l.rolls)
	}
	f.repair = false
	if _, err := l.limited.CreateAdvertisements(oneAdvert); err != nil {
		t.Fatal(err)
	}
	if l.reserves != 1 || l.creates != 1 || l.commits != 1 || len(f.gate.st.Mints) == 0 {
		t.Fatalf("open gate: reserves=%d creates=%d commits=%d state=%+v", l.reserves, l.creates, l.commits, f.gate.st)
	}
	// The mint is pending in the wallet, so the next create waits.
	if _, err := l.limited.CreateAdvertisements(oneAdvert); !errors.Is(err, errMintGated) || l.creates != 1 {
		t.Fatalf("pending mint did not block: %v creates=%d", err, l.creates)
	}
}

func TestLegacyPathCreateErrorStartsTheBackoff(t *testing.T) {
	f := newMintFixture(t, "")
	l := newLegacyMintFixture(t, f)
	l.limited.create = func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
		l.creates++
		return overlay.TaggedBEEF{}, errors.New("wallet down")
	}
	if _, err := l.limited.CreateAdvertisements(oneAdvert); err == nil || errors.Is(err, errMintGated) {
		t.Fatalf("create error = %v", err)
	}
	if _, err := l.limited.CreateAdvertisements(oneAdvert); !errors.Is(err, errMintGated) || l.creates != 1 {
		t.Fatalf("backoff did not hold: %v creates=%d", err, l.creates)
	}
}

func TestLegacyPathRevokeIsNeverGated(t *testing.T) {
	f := newMintFixture(t, "")
	f.repair = true
	l := limitedAdvertiser{Advertiser: &federation.Advertiser{}, mint: f.gate}
	if _, err := l.RevokeAdvertisements(nil); errors.Is(err, errMintGated) {
		t.Fatal("a revoke was gated")
	}
}

func TestChosenPathGateStopsCreatesNotRevokesAndKeepsTheDailyCap(t *testing.T) {
	f := newMintFixture(t, "")
	state := goodneighbour.NewState(goodneighbour.Limits{AdvertMintsPerDay: 1}, nil)
	adv, walletCalls := newLimitedChosenFixture(state, nil)
	var n uint64
	adv.limited.mint = f.gate
	adv.limited.create = func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
		*walletCalls++
		n++
		tagged, _ := mintBeef(t, n)
		return tagged, nil
	}
	adv.current[overlay.ProtocolSLAP] = []*advertiser.Advertisement{{Protocol: overlay.ProtocolSLAP, TopicOrService: "ls_old"}}
	plan := publicationPlan{ship: []string{"tm_a"}}
	gate := newChosenMintGate(state, nil, f.gate)

	f.repair = true
	txs, err := chosenAdvertisementTransactions(adv, plan, gate)
	if err != nil || *walletCalls != 0 || adv.createCalls != 0 {
		t.Fatalf("gated cycle: err=%v wallet_calls=%d", err, *walletCalls)
	}
	if len(txs) != 1 || len(adv.revokeCalls) != 1 {
		t.Fatalf("the revoke was gated: txs=%d revokes=%d", len(txs), len(adv.revokeCalls))
	}
	if state.AdvertLimitTripped() {
		t.Fatal("a gated cycle used the daily cap")
	}

	f.repair = false
	txs, err = chosenAdvertisementTransactions(adv, plan, gate)
	if err != nil || *walletCalls != 1 || len(txs) != 2 || !txs[0].mint {
		t.Fatalf("open gate: err=%v wallet_calls=%d txs=%d", err, *walletCalls, len(txs))
	}
}

func TestChosenPathSubmitErrorCountsForTheLastMintOnly(t *testing.T) {
	f := newMintFixture(t, "")
	mined, txid := mintBeef(t, 1)
	f.gate.RecordCreate(mined, oneAdvert)
	other, _ := mintBeef(t, 2)

	ledger, err := publication.Open(t.TempDir(), nil, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	// The engine has no topic manager, so every local submit fails.
	eng := &engine.Engine{}
	if _, err := ledger.Add(other, overlay.ProtocolSHIP, []string{"https://tracker.example"}); err != nil {
		t.Fatal(err)
	}
	if err := retryPublicationDeliveries(context.Background(), eng, ledger, f.gate); err == nil {
		t.Fatal("the failing submit was not reported")
	}
	if f.gate.st.Streak != 0 {
		t.Fatalf("a submit of another transaction counted: streak=%d", f.gate.st.Streak)
	}
	if _, err := ledger.Add(mined, overlay.ProtocolSHIP, []string{"https://tracker.example"}); err != nil {
		t.Fatal(err)
	}
	_ = retryPublicationDeliveries(context.Background(), eng, ledger, f.gate)
	_ = retryPublicationDeliveries(context.Background(), eng, ledger, f.gate)
	if f.gate.st.Streak != 1 || len(f.gate.st.Mints) != 1 || f.gate.st.Mints[0].TxID != txid || !f.gate.st.Counted {
		t.Fatalf("the mint's submit error: %+v", f.gate.st)
	}
}

func TestLegacyPathSubmitFailureIsSeenWhenTheAdvertIsNotPresentAfterSync(t *testing.T) {
	seed := newAdvertSeed(t)
	adv := seed.node("https://node.example", nil)
	f := newMintFixture(t, "")
	eng := &engine.Engine{Storage: seed.store, HostingURL: "https://node.example", Advertiser: limitedAdvertiser{Advertiser: adv, mint: f.gate}}
	data := []*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_alpha"}}

	tagged, _ := mintBeef(t, 1)
	f.gate.RecordCreate(tagged, data)
	confirmLegacyMint(eng) // nothing was admitted: the engine's submit failed
	if f.gate.st.Streak != 1 {
		t.Fatalf("absent advert: streak=%d, want 1", f.gate.st.Streak)
	}

	tagged, _ = mintBeef(t, 2)
	f.gate.RecordCreate(tagged, data)
	seed.mint(adv, overlay.ProtocolSHIP, "tm_alpha")
	stored, err := adv.FindAllAdvertisements(overlay.ProtocolSHIP)
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored advert fixture: count=%d err=%v", len(stored), err)
	}
	if stored[0].Domain != "https://node.example" || stored[0].TopicOrService != "tm_alpha" {
		t.Fatalf("stored advert fixture = %+v", stored[0])
	}
	if len(f.gate.expect) != 1 || f.gate.expect[0].protocol != overlay.ProtocolSHIP || f.gate.expect[0].name != "tm_alpha" {
		t.Fatalf("expected adverts = %+v", f.gate.expect)
	}
	if slap, err := adv.FindAllAdvertisements(overlay.ProtocolSLAP); err != nil || len(slap) != 0 {
		t.Fatalf("SLAP fixture: count=%d err=%v", len(slap), err)
	}
	confirmLegacyMint(eng)
	if f.gate.st.Streak != 0 {
		t.Fatalf("present advert did not clear the failure: streak=%d", f.gate.st.Streak)
	}
	confirmLegacyMint(eng) // one check per create
	confirmLegacyMint(nil)
}

func TestPublishTopicsCompletedDeliveryClearsMintBackoff(t *testing.T) {
	f := newMintFixture(t, "")
	tagged, txid := mintBeef(t, 40)
	f.gate.RecordCreate(tagged, oneAdvert)
	f.gate.RecordSubmitFailure(txid)
	if f.gate.st.Streak != 1 {
		t.Fatalf("fixture streak = %d", f.gate.st.Streak)
	}

	tracker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(tracker.Close)
	netguard.SetRoundTripperForTest(t, tracker.Client().Transport)
	dir := t.TempDir()
	disk := struct {
		Version int                 `json:"version"`
		Entries []publication.Entry `json:"entries"`
	}{Version: 1, Entries: []publication.Entry{{
		TxID: txid, Protocol: string(overlay.ProtocolSHIP), Beef: tagged.Beef,
		RemainingTrackers: []string{tracker.URL}, FirstSeen: f.clock, LocalSubmitted: true,
	}}}
	body, err := json.Marshal(disk)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, publication.FileName), body, 0o600); err != nil {
		t.Fatal(err)
	}
	ledger, err := publication.Open(dir, nil, func() time.Time { return f.clock })
	if err != nil {
		t.Fatal(err)
	}
	if err := retryPublicationDeliveries(context.Background(), nil, ledger, f.gate); err != nil {
		t.Fatal(err)
	}
	if f.gate.st.Streak != 0 || !f.gate.st.NextAllowed.IsZero() {
		t.Fatalf("completed delivery did not clear backoff: %+v", f.gate.st)
	}
}

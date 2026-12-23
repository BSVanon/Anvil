package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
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

func TestLegacyPathGateRefusesBeforeTheDailyCapAndOpensAfterBackoff(t *testing.T) {
	f := newMintFixture(t, "")
	l := newLegacyMintFixture(t, f)
	f.gate.RecordCreateFailure()
	if _, err := l.limited.CreateAdvertisements(oneAdvert); !errors.Is(err, errMintGated) {
		t.Fatalf("gated create: %v", err)
	}
	if l.reserves != 0 || l.creates != 0 || l.rolls != 0 {
		t.Fatalf("a gated cycle touched the cap or the wallet: reserves=%d creates=%d rollbacks=%d", l.reserves, l.creates, l.rolls)
	}
	f.advance(mintTestInterval)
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
	f.gate.RecordCreateFailure()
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

	f.gate.RecordCreateFailure()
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

	f.advance(mintTestInterval)
	txs, err = chosenAdvertisementTransactions(adv, plan, gate)
	if err != nil || *walletCalls != 1 || len(txs) != 2 || !txs[0].mint {
		t.Fatalf("open gate: err=%v wallet_calls=%d txs=%d", err, *walletCalls, len(txs))
	}
}

func TestChosenPathSubmitErrorCountsForTheLastMintOnly(t *testing.T) {
	f := newMintFixture(t, "")
	other, _ := mintBeef(t, 2)
	f.gate.RecordCreate(other, oneAdvert)
	_, actions, txid := journalMintForBackoffTest(t, "")
	for range 2 {
		if err := actions.retryDelivery(t.Context(), &engine.Engine{}, f.gate, newFederationTestLogger()); err == nil {
			t.Fatal("the failing local admission was not reported")
		}
	}
	if f.gate.st.Streak != 0 {
		t.Fatalf("a submit of another transaction counted: streak=%d", f.gate.st.Streak)
	}
	entry := automaticTestEntries(t, actions)[0]
	f.gate.RecordCreate(overlay.TaggedBEEF{Beef: entry.Original.Signed}, oneAdvert)
	for range 2 {
		_ = actions.retryDelivery(t.Context(), &engine.Engine{}, f.gate, newFederationTestLogger())
	}
	if f.gate.st.Streak != 1 || len(f.gate.st.Mints) != 2 || f.gate.st.Mints[1].TxID != txid || !f.gate.st.Counted {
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
	var delivered atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delivered.Add(1)
		raw, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, trackerSteakFor(raw, r.Header.Get("X-Topics")))
	})
	first, second := httptest.NewTLSServer(handler), httptest.NewTLSServer(handler)
	t.Cleanup(first.Close)
	t.Cleanup(second.Close)
	netguard.SetRoundTripperForTest(t, first.Client().Transport)
	eng, actions, txid := journalMintForBackoffTest(t, first.URL, second.URL)
	entry := automaticTestEntries(t, actions)[0]
	f.gate.RecordCreate(overlay.TaggedBEEF{Beef: entry.Original.Signed}, oneAdvert)
	f.gate.RecordSubmitFailure(txid)
	if f.gate.st.Streak != 1 {
		t.Fatalf("fixture streak = %d", f.gate.st.Streak)
	}

	if err := actions.retryDelivery(t.Context(), eng, f.gate, newFederationTestLogger()); err != nil {
		t.Fatal(err)
	}
	if delivered.Load() != 2 || f.gate.st.Streak != 0 || !f.gate.st.NextAllowed.IsZero() {
		t.Fatalf("completed %d deliveries with backoff %+v", delivered.Load(), f.gate.st)
	}
}

func journalMintForBackoffTest(t *testing.T, trackers ...string) (*engine.Engine, *automaticAdverts, string) {
	t.Helper()
	admin := newAdvertAdminFixture(t)
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	p, verify, _ := newAdvertPosterFixture(t, admin.ops.DataDir, funding)
	actions := openAutomaticAdverts(admin.ops.DataDir, p, funding.wallet, funding.key, verify)
	admin.adv.Automatic = actions
	for _, tracker := range trackers {
		if tracker != "" {
			actions.trackers.ship = append(actions.trackers.ship, tracker)
		}
	}
	tagged, err := admin.adv.CreateAdvertisements(oneAdvert)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := transaction.NewTransactionFromBEEF(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	return admin.eng, actions, tx.TxID().String()
}

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// offlineUnspentAnswer is a spend checker whose providers all answer unspent.
type offlineUnspentAnswer struct{ advertSpendAnswer }

func (offlineUnspentAnswer) Check(context.Context, string) (bool, string, error) {
	return false, "", nil
}

// offlineCleanStatus is a status check whose sources answer clean.
type offlineCleanStatus struct{}

func (offlineCleanStatus) OriginalStatus(context.Context, string) nodepost.OriginalStatus {
	return nodepost.StatusClean
}

func TestChosenReplayKeepsBothProtocolsAfterEngineInterruption(t *testing.T) {
	testChosenReplayMixedMint(t, false)
}

func TestChosenReplayDeliversMinedOfflineReplacement(t *testing.T) {
	testChosenReplayMixedMint(t, true)
}

func testChosenReplayMixedMint(t *testing.T, replace bool) {
	t.Helper()
	f := newAdvertAdminFixture(t)
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	funding.addFunding(t, 50_000, true)
	dir := f.ops.DataDir
	p, verify, _ := newAdvertPosterFixture(t, dir, funding)
	f.adv.Wallet = funding.wallet.Wallet()
	initialActions := openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	trackers := publicationTrackers{ship: []string{"https://ship.invalid"}, slap: []string{"https://slap.invalid"}}
	initialActions.trackers = trackers
	f.adv.Automatic = initialActions

	// The engine's combined mint has completed Submit. Stop before admission.
	const topic, service = "tm_example", "ls_example"
	mixed, err := f.adv.CreateAdvertisements([]*advertiser.AdvertisementData{
		{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: topic},
		{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: service},
	})
	if err != nil || len(p.submitted) != 1 {
		t.Fatalf("build mixed mint: module submissions %v, error %v", p.submitted, err)
	}
	original := p.submitted[0]
	winner := original
	key := (automaticAdvertRecord{Names: []string{service, topic}}).key()
	funding.wallet.Close()
	if replace {
		for range 2 {
			funding.mine(t, transaction.NewTransaction())
		}
		if rows := p.Doctor(funding.headers.Tip()); len(rows) != 1 || rows[0].Code != "advert_pending" {
			t.Fatalf("original did not reach the alarm: %+v", rows)
		}
		lock, err := nodepost.LockDataDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		offline, err := wallet.OpenAdvertRecovery(funding.key.Wif(), funding.dir, funding.headers, newFederationTestLogger())
		if err != nil {
			lock.Close()
			t.Fatal(err)
		}
		// The offline command opens its own poster with an all-provider
		// spend checker and the original's status check; every provider
		// answers unspent and every status source clean here.
		recovery := nodepost.Open(dir, 2, nodepost.Dependencies{Headers: funding.headers,
			Proofs: nodePostProofs{local: funding.proofs, headers: funding.headers}, Spends: offlineUnspentAnswer{true}, Status: offlineCleanStatus{}})
		winner, err = recovery.ReplaceOffline(t.Context(), lock, key, offline.PrepareAdvertReplacement(funding.key.Wif()))
		offline.Close()
		lock.Close()
		if err != nil || winner == original || winner == "" {
			t.Fatalf("replace %s: %q, %v", original, winner, err)
		}
	}
	reopened, err := wallet.New(funding.key.Wif(), funding.dir, funding.headers, funding.proofs, nil, nil, newFederationTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	funding.wallet = reopened
	if replace {
		funding.addFunding(t, 50_000, true)
	}
	walk := &advertModuleWalk{}
	if replace {
		verify.spends = advertSpendFunc(func(_ context.Context, _, retryID string) bool { return retryID != original })
		p = &observedAdvertPoster{t: t, wallet: reopened, Poster: nodepost.Open(dir, 2, nodepost.Dependencies{
			Headers: funding.headers, Proofs: verify.proofs, Wallet: reopened,
			Broadcaster: wallet.AdvertBroadcaster{Broadcaster: walk, Wallet: reopened, Verify: verify.verify},
		})}
	} else {
		p, verify, _ = newAdvertPosterFixture(t, dir, funding)
	}
	actions := openAutomaticAdverts(dir, p, reopened, funding.key, verify)
	f.adv.Wallet, f.adv.Automatic = reopened.Wallet(), actions

	deliveries := make(map[string][]string)
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		_, _, id, err := transaction.ParseBeef(body)
		if err != nil {
			return nil, err
		}
		deliveries[r.URL.Host+r.Header.Get("X-Topics")] = append(deliveries[r.URL.Host+r.Header.Get("X-Topics")], id.String())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(trackerSteak(r)))}, nil
	}))
	plan := publicationPlan{ship: []string{topic}, slap: []string{service}}
	mine := mixed.Beef
	if replace {
		// Exercise each overlapping key while the recovery pair is held.
		for _, advert := range []*advertiser.AdvertisementData{
			{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: topic},
			{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: service},
		} {
			if _, err := f.adv.CreateAdvertisements([]*advertiser.AdvertisementData{advert}); !errors.Is(err, nodepost.ErrPending) {
				t.Fatalf("minted an overlapping name while replacements were pending: %v", err)
			}
		}
		if err := p.Process(t.Context()); err != nil || !slices.Equal(walk.ids, []string{winner}) {
			t.Fatalf("post the replacement only: posts %v, error %v", walk.ids, err)
		}
		mine = walk.beefs[0]
	}
	tx, err := transaction.NewTransactionFromBEEF(mine)
	if err != nil {
		t.Fatal(err)
	}
	funding.mine(t, tx)
	mined, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := funding.proofs.StoreBEEF(mined); err != nil {
		t.Fatal(err)
	}
	if replace {
		for range 5 {
			funding.mine(t, transaction.NewTransaction())
		}
	}
	if err := p.Process(t.Context()); err != nil || !p.Pending(key) {
		t.Fatalf("mint did not retire: %v, %v", err, p.DoctorUnknownTip())
	}
	verified := actions.proofs.spends
	actions.proofs.spends = advertSpendAnswer(false)
	if err := syncChosenAdvertisements(t.Context(), f.eng, f.adv, plan, trackers); !errors.Is(err, wallet.ErrAdvertFunding) {
		t.Fatalf("expected first admission to fail: %v", err)
	}
	if !p.Pending(key) || len(deliveries) != 0 || len(p.submitted) != 0 {
		t.Fatal("failed admission lifted coverage or delivered an advert")
	}
	actions.now = func() time.Time { return time.Now().Add(publication.Expiry + time.Hour) }
	actions.proofs.spends = verified
	for range 2 {
		if err := syncChosenAdvertisements(t.Context(), f.eng, f.adv, plan, trackers); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string][]string{
		`ship.invalid["tm_ship"]`: {winner},
		`slap.invalid["tm_slap"]`: {winner},
	}
	if p.Pending(key) || len(p.submitted) != 0 || !reflect.DeepEqual(deliveries, want) {
		t.Fatalf("after restart and retirement: new module submissions %v, tracker deliveries %v, want %v", p.submitted, deliveries, want)
	}
	assertNoLegacyAdvertFiles(t, dir)
}

func TestChosenReplayRequiresLegacyMigrationBeforeDelivery(t *testing.T) {
	f := newAdvertAdminFixture(t)
	dir := f.ops.DataDir
	tagged, err := f.adv.CreateAdvertisements(oneAdvert)
	if err != nil {
		t.Fatal(err)
	}
	writeLegacyPublicationFixture(t, dir, tagged, overlay.ProtocolSHIP, []string{"https://tracker.invalid"}, time.Now())
	p := nodepost.Open(dir, 2, nodepost.Dependencies{})
	actions := openAutomaticAdverts(dir, p, nil, nil, advertFundingProofs{})
	f.adv.Automatic = actions
	var deliveries int
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(r *http.Request) (*http.Response, error) {
		deliveries++
		if entries := automaticTestEntries(t, actions); len(entries) != 1 || entries[0].Kind != nodepost.LegacyDelivery ||
			entries[0].Outcome != advertTestTaggedID(t, tagged) || !entries[0].LocalAdmitted {
			t.Fatal("legacy tracker send lacked a journal entry with a local admission checkpoint")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(trackerSteak(r)))}, nil
	}))
	if err := actions.retryDelivery(t.Context(), f.eng, nil, newFederationTestLogger()); err != nil || deliveries != 0 {
		t.Fatalf("retry before import performed delivery, %d sends, error %v", deliveries, err)
	}
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`)
	if err := p.MigrateLegacyDelivery(); err != nil {
		t.Fatal(err)
	}
	if err := actions.retryDelivery(t.Context(), f.eng, nil, newFederationTestLogger()); err != nil ||
		deliveries != 1 || len(automaticTestEntries(t, actions)) != 0 {
		t.Fatalf("retry after import failed, %d sends, error %v", deliveries, err)
	}
	assertNoLegacyAdvertFiles(t, dir)
}

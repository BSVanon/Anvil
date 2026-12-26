package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

type countingAdvertMintWallet struct {
	*wallet.NodeWallet
	builds int
}

func (w *countingAdvertMintWallet) BuildAdvertMint(ctx context.Context, key *ec.PrivateKey, args sdk.CreateActionArgs, verify func(context.Context, string) ([]byte, error), keep func([]byte, string) error) (nodepost.Candidate, error) {
	w.builds++
	return w.NodeWallet.BuildAdvertMint(ctx, key, args, verify, keep)
}

func TestChosenPublicationRetriesFirstMintAfterAdmissionFailure(t *testing.T) {
	f := newAdvertAdminFixture(t)
	arc := &advertARC{}
	arcServer := httptest.NewServer(http.HandlerFunc(arc.serve))
	t.Cleanup(arcServer.Close)
	arcClient := txrelay.NewARCClient(arcServer.URL, "")
	funding := openFundedAdvertWallet(t, 50_000, arcClient, true)
	p, verify, walk := newAdvertPosterFixture(t, f.ops.DataDir, funding)
	builds := &countingAdvertMintWallet{NodeWallet: funding.wallet}
	f.adv.Wallet = funding.wallet.Wallet()
	actions := openAutomaticAdverts(f.ops.DataDir, p, builds, funding.key, verify)
	f.adv.Automatic = actions
	now := time.Now()
	initial := len(arc.posted())
	good := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	mint := newAdvertMintGateAt(f.ops.DataDir, mintTestInterval, walletMintSources(funding.wallet), nil, func() time.Time { return now })
	adv := limitChosenAdvertiser(f.adv, good, mint)
	gate := newChosenMintGate(good, nil, mint)
	plan := publicationPlan{ship: []string{"tm_example"}}
	var delivered, admitted []string
	observeDurableAdvertAdmission(t, f, &admitted)

	var trackerHits atomic.Int32
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/submit" {
			http.NotFound(w, request)
			return
		}
		trackerHits.Add(1)
		raw, _ := io.ReadAll(request.Body)
		_, _ = io.WriteString(w, trackerSteakFor(raw, request.Header.Get("X-Topics")))
	}))
	t.Cleanup(tracker.Close)
	trackers := publicationTrackers{ship: []string{tracker.URL}}
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == arcServer.Listener.Addr().String() {
			return http.DefaultTransport.RoundTrip(request)
		}
		if request.URL.Host != tracker.Listener.Addr().String() {
			return nil, errors.New("unexpected tracker request")
		}
		raw, err := request.GetBody()
		if err != nil {
			return nil, err
		}
		defer raw.Close()
		beef, err := io.ReadAll(raw)
		if err != nil {
			return nil, err
		}
		_, _, id, err := transaction.ParseBeef(beef)
		if err != nil || id == nil {
			t.Fatalf("tracker received invalid BEEF: %v", err)
		}
		entries, err := p.Entries()
		if err != nil || len(entries) != 1 || !entries[0].LocalAdmitted || entries[0].Original.TxID != id.String() {
			t.Fatalf("tracker reached before local admission for %s", id)
		}
		delivered = append(delivered, id.String())
		return http.DefaultTransport.RoundTrip(request)
	}))
	unavailable := errors.New("local admission unavailable")
	actions.proofs.spends = advertSpendFunc(func(_ context.Context, _, retryID string) bool { return retryID == "" })
	if err := syncChosenAdvertisements(t.Context(), f.eng, adv, plan, trackers, gate); !errors.Is(err, wallet.ErrAdvertFunding) {
		t.Fatalf("%v: got %v", unavailable, err)
	}
	first := p.submitted
	if len(first) != 1 || len(delivered) != 0 || len(admitted) != 0 || len(arc.posted()) != initial {
		t.Fatalf("failed admission: module submissions %v, admissions %v, deliveries %v, toolbox posts %v", first, admitted, delivered, arc.posted()[initial:])
	}
	if err := p.Process(t.Context()); err != nil || !slices.Equal(walk.ids, first) {
		t.Fatalf("module post: %v, %v", walk.ids, err)
	}
	now = now.Add(3 * mintTestInterval)
	funding.wallet.Close()
	arcClient = txrelay.NewARCClient(arcServer.URL, "")
	broadcaster := txrelay.NewBroadcaster(txrelay.NewMempool(), arcClient, newFederationTestLogger())
	reopened, err := wallet.New(funding.key.Wif(), funding.dir, funding.headers, funding.proofs, broadcaster, arcClient, newFederationTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	funding.wallet = reopened
	p, verify, _ = newAdvertPosterFixture(t, f.ops.DataDir, funding)
	builds.NodeWallet = reopened
	actions = openAutomaticAdverts(f.ops.DataDir, p, builds, funding.key, verify)
	f.adv.Automatic = actions
	f.adv.Wallet = reopened.Wallet()
	overlapping := []string{"tm_second", plan.ship[0]}
	tagged, err := actions.Withdraw(t.Context(), overlapping, []string{"tm_ship"}, func(func([]byte) error) (overlay.TaggedBEEF, error) {
		t.Fatal("withdrawal started with a name held by the earlier mint")
		return overlay.TaggedBEEF{}, nil
	})
	if !errors.Is(err, nodepost.ErrPending) || len(tagged.Beef) != 0 {
		t.Fatalf("overlapping withdrawal returned %v", err)
	}
	mint = newAdvertMintGateAt(f.ops.DataDir, mintTestInterval, walletMintSources(reopened), nil, func() time.Time { return now })
	adv, gate = limitChosenAdvertiser(f.adv, good, mint), newChosenMintGate(good, nil, mint)
	if err := syncChosenAdvertisements(t.Context(), f.eng, adv, plan, trackers, gate); err != nil {
		t.Fatal(err)
	}
	if builds.builds != 1 || trackerHits.Load() != 1 || len(p.submitted) != 0 || len(arc.posted()) != initial ||
		!slices.Equal(admitted, first) || !slices.Equal(delivered, first) {
		t.Fatalf("recovery of %v: builds %d, tracker hits %d, module submissions %v, admissions %v, deliveries %v, toolbox posts %v",
			first, builds.builds, trackerHits.Load(), p.submitted, admitted, delivered, arc.posted()[initial:])
	}
	assertNoLegacyAdvertFiles(t, f.ops.DataDir)
}

// Historical submits skip the engine's OnAdmission notification. Observe
// their storage commit so the same hook sees the actual local admission.
type advertAdmissionObserver struct {
	*anvilstorage.Storage
	onAdmission func(*chainhash.Hash, *overlay.Steak, []byte)
}

func (o advertAdmissionObserver) InsertOutputs(ctx context.Context, topic string, id *chainhash.Hash,
	outputs []uint32, consumed []*transaction.Outpoint, beef *transaction.Beef, ancillary []*chainhash.Hash,
) error {
	if err := o.Storage.InsertOutputs(ctx, topic, id, outputs, consumed, beef, ancillary); err != nil {
		return err
	}
	o.onAdmission(id, nil, nil)
	return nil
}

func observeDurableAdvertAdmission(t *testing.T, f *advertAdminFixture, admitted *[]string) {
	t.Helper()
	f.eng.OnAdmission = func(id *chainhash.Hash, _ *overlay.Steak, _ []byte) {
		if slices.Contains(*admitted, id.String()) {
			return
		}
		*admitted = append(*admitted, id.String())
		entries, err := nodepost.Open(f.ops.DataDir, 0, nodepost.Dependencies{}).Entries()
		if err != nil || !slices.ContainsFunc(entries, func(entry nodepost.Entry) bool {
			return entry.Stage == nodepost.StageSigned && entry.Original.TxID == id.String() && len(entry.Original.Signed) != 0
		}) {
			t.Errorf("local admission preceded the durable signed record for %s: %v", id, err)
		}
	}
	f.eng.Storage = advertAdmissionObserver{Storage: f.seed.store, onAdmission: f.eng.OnAdmission}
}

type chosenSaveFaultPoster struct {
	*observedAdvertPoster
	beforeSave func()
}

func (p chosenSaveFaultPoster) Submit(ctx context.Context, key string, raw []byte, ref string, coins []string) (string, error) {
	p.beforeSave()
	return p.observedAdvertPoster.Submit(ctx, key, raw, ref, coins)
}

func TestChosenPublicationRecordsSignedMintBeforeAdmission(t *testing.T) {
	f := newAdvertAdminFixture(t)
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	p, verify, walk := newAdvertPosterFixture(t, f.ops.DataDir, funding)
	f.adv.Wallet = funding.wallet.Wallet()
	f.adv.Automatic = openAutomaticAdverts(f.ops.DataDir, p, funding.wallet, funding.key, verify)
	var admissions []string
	observeDurableAdvertAdmission(t, f, &admissions)
	plan := publicationPlan{ship: []string{"tm_example"}}
	if err := syncChosenAdvertisements(t.Context(), f.eng, f.adv, plan, publicationTrackers{}); err != nil {
		t.Fatal(err)
	}
	if len(admissions) != 1 || !slices.Equal(admissions, p.submitted) || len(walk.ids) != 0 {
		t.Fatalf("local admissions %v, durable checkpoints %v, posts %v", admissions, p.submitted, walk.ids)
	}
	assertNoLegacyAdvertFiles(t, f.ops.DataDir)
}

func TestChosenPublicationSignedSaveFailureIsPending(t *testing.T) {
	f := newAdvertAdminFixture(t)
	dir := f.ops.DataDir
	arc := &advertARC{}
	funding := openFundedAdvertWallet(t, 50_000, arc.client(t), true)
	initial := len(arc.posted())
	p, verify, walk := newAdvertPosterFixture(t, dir, funding)
	path := filepath.Join(dir, publication.JournalFileName)
	var interrupted bool
	fault := chosenSaveFaultPoster{observedAdvertPoster: p, beforeSave: func() {
		if err := os.Rename(path, path+".intent"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		interrupted = true
	}}
	f.adv.Wallet = funding.wallet.Wallet()
	f.adv.Automatic = openAutomaticAdverts(dir, fault, funding.wallet, funding.key, verify)
	var admissions []string
	observeDurableAdvertAdmission(t, f, &admissions)
	var deliveries int
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(req *http.Request) (*http.Response, error) {
		deliveries++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(trackerSteak(req))), Request: req}, nil
	}))
	trackers := publicationTrackers{ship: []string{"https://tracker.invalid"}}
	plan := publicationPlan{ship: []string{"tm_example"}}
	err := syncChosenAdvertisements(t.Context(), f.eng, f.adv, plan, trackers)
	if !interrupted || !errors.Is(err, nodepost.ErrPending) {
		t.Fatalf("failed signed checkpoint did not return pending: %v", err)
	}
	if err := p.Process(t.Context()); !errors.Is(err, nodepost.ErrDurability) {
		t.Fatalf("poster did not refuse unavailable journal: %v", err)
	}
	if len(admissions) != 0 || deliveries != 0 || len(p.submitted) != 0 || len(walk.ids) != 0 || len(arc.posted()) != initial {
		t.Fatalf("failed write caused admission %v, tracker delivery %d, module posts %v or a wallet post", admissions, deliveries, walk.ids)
	}
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`)
	assertNoLegacyAdvertFiles(t, dir)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".intent", path); err != nil {
		t.Fatal(err)
	}
	reopened, verify, walk := newAdvertPosterFixture(t, dir, funding)
	f.adv.Automatic = openAutomaticAdverts(dir, reopened, funding.wallet, funding.key, verify)
	if err := syncChosenAdvertisements(t.Context(), f.eng, f.adv, plan, trackers); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Process(t.Context()); err != nil || deliveries != 1 || len(admissions) != 1 ||
		!slices.Equal(admissions, reopened.submitted) || !slices.Equal(walk.ids, admissions) || len(arc.posted()) != initial {
		t.Fatalf("recovery admissions %v, tracker deliveries %d, submissions %v, posts %v, error %v", admissions, deliveries, reopened.submitted, walk.ids, err)
	}
	assertNoLegacyAdvertFiles(t, dir)
}

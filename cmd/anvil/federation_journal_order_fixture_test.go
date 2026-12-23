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
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// localAdmissions records each local storage commit in order.
type localAdmissions struct {
	*anvilstorage.Storage
	ids *[]string
}

func (s localAdmissions) InsertOutputs(ctx context.Context, topic string, id *chainhash.Hash,
	outputs []uint32, consumed []*transaction.Outpoint, beef *transaction.Beef, ancillary []*chainhash.Hash,
) error {
	if err := s.Storage.InsertOutputs(ctx, topic, id, outputs, consumed, beef, ancillary); err != nil {
		return err
	}
	*s.ids = append(*s.ids, id.String())
	return nil
}

// mintReservations counts every mint reservation, which precedes signing.
type mintReservations struct {
	*observedAdvertPoster
	mints int
}

func (p *mintReservations) Reserve(key string, kind nodepost.Kind, intent nodepost.Intent, trackers []nodepost.Tracker, now time.Time) error {
	if kind == nodepost.Mint {
		p.mints++
	}
	return p.observedAdvertPoster.Reserve(key, kind, intent, trackers, now)
}

// removalOrder is one node with a journaled mint of several SHIP names, real
// wallet funding, a local overlay and trackers recorded per URL.
type removalOrder struct {
	t        *testing.T
	f        *advertAdminFixture
	funding  fundedAdvertWallet
	p        *mintReservations
	a        *automaticAdverts
	adv      advertiser.Advertiser
	plan     publicationPlan
	mint     *transaction.Transaction
	removed  []string
	sent     map[string][]string // request order per tracker URL
	refuse   func(url, txid string) bool
	local    []string
	spent    map[string]string // coin to competing txid
	clock    time.Duration
	trackers []string
	verify   advertFundingProofs
	revokes  *revokeWallet
}

// revokeWallet counts withdrawal builds and can refuse them as unfunded.
type revokeWallet struct {
	sdk.Interface
	creates int
	short   bool
}

func (w *revokeWallet) CreateAction(ctx context.Context, args sdk.CreateActionArgs, originator string) (*sdk.CreateActionResult, error) {
	w.creates++
	if w.short {
		return nil, errors.New("insufficient funds")
	}
	return w.Interface.CreateAction(ctx, args, originator)
}

func (r *removalOrder) Check(_ context.Context, coin string) (bool, string, error) {
	id, ok := r.spent[coin]
	return ok, id, nil
}

// newRemovalOrder mints names (in output order) for trackers. With admit
// false the first local admission fails, as when the funding check is down.
// With refuseMint every tracker answers 503 to the mint until refuse changes.
func newRemovalOrder(t *testing.T, names []string, admit, refuseMint bool, trackers ...string) *removalOrder {
	t.Helper()
	r := &removalOrder{t: t, f: newAdvertAdminFixture(t), sent: map[string][]string{}, spent: map[string]string{}, trackers: trackers}
	r.refuse = func(_, txid string) bool { return refuseMint && r.mint != nil && txid == r.mintID() }
	r.funding = openFundedAdvertWallet(t, 50_000, nil, true)
	r.funding.addFunding(t, 50_000, true)
	dir := r.f.ops.DataDir
	proofs := nodePostProofs{local: r.funding.proofs, headers: r.funding.headers}
	verify := advertFundingProofs{headers: r.funding.headers, proofs: proofs, spends: advertSpendAnswer(true)}
	poster := nodepost.Open(dir, 2, nodepost.Dependencies{Headers: r.funding.headers, Proofs: proofs, Spends: r,
		Wallet: r.funding.wallet, Broadcaster: wallet.AdvertBroadcaster{Broadcaster: &advertModuleWalk{}, Verify: verify.verify, Wallet: r.funding.wallet}})
	r.p = &mintReservations{observedAdvertPoster: &observedAdvertPoster{Poster: poster, t: t, wallet: r.funding.wallet}}
	r.verify = verify
	r.revokes = &revokeWallet{Interface: r.funding.wallet.Wallet()}
	r.reopen()
	r.a.trackers = publicationTrackers{ship: trackers}
	r.f.adv.Wallet = r.revokes
	r.f.eng.ChainTracker = r.funding.headers
	r.f.eng.Storage = localAdmissions{Storage: r.f.seed.store, ids: &r.local}
	r.funding.wallet.SetNodePoster(poster)
	netguard.SetRoundTripperForTest(t, publicationRoundTripper(func(req *http.Request) (*http.Response, error) {
		beef, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_, _, txid, err := transaction.ParseBeef(beef)
		if err != nil || txid == nil {
			return nil, errors.New("invalid tracker BEEF")
		}
		url := req.URL.Scheme + "://" + req.URL.Host
		r.sent[url] = append(r.sent[url], txid.String())
		status := http.StatusOK
		if r.refuse(url, txid.String()) {
			status = http.StatusServiceUnavailable
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(trackerSteak(req))), Request: req}, nil
	}))

	var data []*advertiser.AdvertisementData
	for _, name := range names {
		data = append(data, &advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: name})
	}
	r.plan = publicationPlan{ship: names}
	tagged, err := r.f.adv.CreateAdvertisements(data)
	if err != nil {
		t.Fatal(err)
	}
	if r.mint, err = transaction.NewTransactionFromBEEF(tagged.Beef); err != nil {
		t.Fatal(err)
	}
	for i, name := range names {
		if ad, err := federation.ParseAdvertisement(r.mint.Outputs[i].LockingScript); err != nil || ad.TopicOrService != name {
			t.Fatalf("fixture output %d is not %s: %v", i, name, err)
		}
	}
	if !admit {
		r.a.proofs.spends = advertSpendAnswer(false)
	}
	err = r.a.retryDelivery(t.Context(), r.f.eng, nil, newFederationTestLogger())
	r.a.proofs.spends = advertSpendAnswer(true)
	if !admit && !errors.Is(err, wallet.ErrAdvertFunding) {
		t.Fatalf("did not exercise the initial local admission failure: %v", err)
	}
	if admit != slices.Contains(r.local, r.mintID()) {
		t.Fatalf("initial local admission = %v, want %v", !admit, admit)
	}
	return r
}

// reopen replaces the automatic actions, as a restart does.
func (r *removalOrder) reopen() {
	r.a = openAutomaticAdverts(r.f.ops.DataDir, r.p, r.funding.wallet, r.funding.key, r.verify)
	r.a.now = func() time.Time { return time.Now().Add(r.clock) }
	r.f.adv.Automatic = r.a
}

func (r *removalOrder) mintID() string { return r.mint.TxID().String() }

func (r *removalOrder) outpoint(i int) string {
	return (transaction.Outpoint{Txid: *r.mint.TxID(), Index: uint32(i)}).String()
}

// remove applies an explicit removal of more names, keeping earlier ones.
func (r *removalOrder) remove(names ...string) {
	r.t.Helper()
	r.removed = append(r.removed, names...)
	r.writeRemovals()
}

// restore declares removed names again.
func (r *removalOrder) restore(names ...string) {
	r.t.Helper()
	r.removed = slices.DeleteFunc(r.removed, func(name string) bool { return slices.Contains(names, name) })
	r.writeRemovals()
}

func (r *removalOrder) writeRemovals() {
	r.t.Helper()
	policy := []operations.AdvertNames{}
	for _, name := range r.removed {
		policy = append(policy, operations.AdvertNames{Manager: name, Removed: true})
	}
	dir := r.f.ops.DataDir
	if err := os.WriteFile(filepath.Join(dir, "declared-advert-removals.json"), retentionFix2Record(r.t, policy), 0o600); err != nil {
		r.t.Fatal(err)
	}
	if r.adv == nil {
		var bootErr error
		r.adv = retainDeclaredAdverts(limitedAdvertiser{Advertiser: r.f.adv}, dir, r.plan.wants, &bootErr)
		r.f.eng.Advertiser = r.adv
	}
	advertRetentionFor(r.adv).pruneRemovals(r.t.Context(), newFederationTestLogger())
}

// settle mines tx one block deep and lets the poster settle it.
func (r *removalOrder) settle(tx *transaction.Transaction) {
	r.t.Helper()
	r.funding.mine(r.t, tx)
	r.storeProof(tx)
	if err := r.p.Process(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *removalOrder) storeProof(tx *transaction.Transaction) {
	r.t.Helper()
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.funding.proofs.StoreBEEF(beef); err != nil {
		r.t.Fatal(err)
	}
}

// compete settles child to a competing spend of its first input, six deep.
func (r *removalOrder) compete(child nodepost.Entry) string {
	r.t.Helper()
	return r.competeCoin(child.Original.Funding[0])
}

// competeCoin mines a six-deep competing spend of one coin and processes it.
func (r *removalOrder) competeCoin(spent string) string {
	r.t.Helper()
	coin, err := transaction.OutpointFromString(spent)
	if err != nil {
		r.t.Fatal(err)
	}
	competitor := transaction.NewTransaction()
	competitor.Inputs = []*transaction.TransactionInput{{SourceTXID: &coin.Txid, SourceTxOutIndex: coin.Index,
		UnlockingScript: script.NewFromBytes([]byte{script.OpTRUE})}}
	competitor.Outputs = []*transaction.TransactionOutput{{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{script.OpTRUE})}}
	r.funding.mine(r.t, competitor)
	r.storeProof(competitor)
	for i := range 5 {
		filler := transaction.NewTransaction()
		filler.Outputs = []*transaction.TransactionOutput{{Satoshis: uint64(i + 1), LockingScript: script.NewFromBytes([]byte{script.OpTRUE})}}
		r.funding.mine(r.t, filler)
	}
	r.spent[coin.String()] = competitor.TxID().String()
	if err := r.p.Process(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	return competitor.TxID().String()
}

// sync runs one chosen sync for trackers, or the fixture's trackers.
func (r *removalOrder) sync(trackers ...string) {
	r.t.Helper()
	if trackers == nil {
		trackers = r.trackers
	}
	// A refusing tracker is reported; the sync itself must continue.
	_ = syncChosenAdvertisements(r.t.Context(), r.f.eng, r.adv, r.plan, publicationTrackers{ship: trackers})
}

// syncClean reopens the automatic actions, as after a restart, and runs one
// chosen sync that must report no error.
func (r *removalOrder) syncClean() {
	r.t.Helper()
	r.reopen()
	if err := syncChosenAdvertisements(r.t.Context(), r.f.eng, r.adv, r.plan, publicationTrackers{ship: r.trackers}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *removalOrder) entries() []nodepost.Entry {
	r.t.Helper()
	return automaticTestEntries(r.t, r.a)
}

func (r *removalOrder) withdrawals() []nodepost.Entry {
	var out []nodepost.Entry
	for _, entry := range r.entries() {
		if entry.Kind == nodepost.AutomaticWithdrawal {
			out = append(out, entry)
		}
	}
	return out
}

func (r *removalOrder) parentJournaled() bool {
	return slices.ContainsFunc(r.entries(), func(e nodepost.Entry) bool { return e.Kind == nodepost.Mint })
}

// assertSent checks the requests one tracker URL received, in order.
func (r *removalOrder) assertSent(url string, want ...string) {
	r.t.Helper()
	if !slices.Equal(r.sent[url], want) {
		r.t.Fatalf("%s received %v, want %v", url, r.sent[url], want)
	}
}

// assertLocalBefore checks the local store committed first before second.
func (r *removalOrder) assertLocalBefore(first, second string) {
	r.t.Helper()
	i, j := slices.Index(r.local, first), slices.Index(r.local, second)
	if i < 0 || j < 0 || i > j {
		r.t.Fatalf("local commits %v, want %s before %s", r.local, first, second)
	}
}

// assertLive checks the names the local store lists as live adverts, each at
// its original mint output.
func (r *removalOrder) assertLive(names ...string) {
	r.t.Helper()
	ads, err := r.f.adv.FindAllAdvertisements(overlay.ProtocolSHIP)
	if err != nil {
		r.t.Fatal(err)
	}
	var live []string
	for _, ad := range ads {
		_, _, txid, err := transaction.ParseBeef(ad.Beef)
		if err != nil || txid == nil || txid.String() != r.mintID() || !slices.Contains(r.plan.ship, ad.TopicOrService) ||
			int(ad.OutputIndex) != slices.Index(r.plan.ship, ad.TopicOrService) {
			r.t.Fatalf("live %s advert is not its original mint output: %v", ad.TopicOrService, err)
		}
		live = append(live, ad.TopicOrService)
	}
	slices.Sort(live)
	want := slices.Clone(names)
	slices.Sort(want)
	if !slices.Equal(live, want) {
		r.t.Fatalf("local live adverts %v, want %v", live, want)
	}
}

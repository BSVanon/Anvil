package main

import (
	"bytes"
	"errors"
	"hash/fnv"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type nameRecordingAdvertiser struct {
	limitedChosenFixture
	incoming [][]string
	replies  []overlay.TaggedBEEF
	errors   []error
}

func advertDataNames(items []*advertiser.AdvertisementData) []string {
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, string(item.Protocol)+":"+item.TopicOrServiceName)
	}
	return names
}

func (a *nameRecordingAdvertiser) CreateAdvertisements(items []*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	a.incoming = append(a.incoming, advertDataNames(items))
	reply, err := a.limitedChosenFixture.CreateAdvertisements(items)
	a.replies = append(a.replies, reply)
	a.errors = append(a.errors, err)
	return reply, err
}

func nameFixtureBEEF(t *testing.T, names []string) overlay.TaggedBEEF {
	t.Helper()
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(strings.Join(names, ",")))
	beef, _ := mintBeef(t, uint64(hash.Sum32()))
	// Keep the test's synthetic transaction out of the real admission path.
	beef.Topics = []string{"tm_unknown"}
	return beef
}

type advertNameFixture struct {
	adv                          *nameRecordingAdvertiser
	gate                         *advertMintGate
	gateChecks, trips            int
	reserves, commits, rollbacks []int
	created                      [][]string
}

func newAdvertNameFixture(t *testing.T) *advertNameFixture {
	t.Helper()
	mint := newMintFixture(t, "")
	state := goodneighbour.NewState(goodneighbour.Limits{AdvertMintsPerDay: 10}, nil)
	raw := federation.NewAdvertiser(nil, "https://node.example", nil, nil, nil)
	f := &advertNameFixture{gate: mint.gate, adv: &nameRecordingAdvertiser{
		limitedChosenFixture: limitedChosenFixture{
			chosenRecordingAdvertiser: &chosenRecordingAdvertiser{current: make(map[overlay.Protocol][]*advertiser.Advertisement)},
			limited:                   limitChosenAdvertiser(raw, state, mint.gate).(limitedAdvertiser),
		},
	}}
	limited := &f.adv.limited
	wireAdvertNameRetention(t, limited)
	limited.tripped = func() bool { f.trips++; return false }
	limited.reserve = func(n int) bool { f.reserves = append(f.reserves, n); return true }
	limited.commit = func(n int) { f.commits = append(f.commits, n) }
	limited.rollback = func(n int) { f.rollbacks = append(f.rollbacks, n) }
	limited.create = func(items []*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
		names := advertDataNames(items)
		f.created = append(f.created, names)
		return nameFixtureBEEF(t, names), nil
	}
	now := mint.gate.now
	mint.gate.now = func() time.Time { f.gateChecks++; return now() }
	return f
}

func wireAdvertNameRetention(t *testing.T, limited *limitedAdvertiser) string {
	t.Helper()
	root := t.TempDir()
	record := filepath.Join(root, operations.AdvertRetentionFile)
	if err := os.WriteFile(record, retentionFix2Record(t, []operations.AdvertNames{}), 0o600); err != nil {
		t.Fatal(err)
	}
	wanted := func(overlay.Protocol, string) bool { return true }
	var bootErr error
	*limited = retainDeclaredAdverts(*limited, root, wanted, &bootErr).(limitedAdvertiser)
	return record
}

func (f *advertNameFixture) checkMint(t *testing.T, count int, names []string, reply overlay.TaggedBEEF) {
	t.Helper()
	if !slices.Equal(f.reserves, []int{count}) || !slices.Equal(f.commits, []int{count}) || len(f.rollbacks) != 0 ||
		len(f.created) != 1 || !slices.Equal(f.created[0], names) {
		t.Fatalf("reservations %v commits %v rollbacks %v create calls %v, want one mint of %v",
			f.reserves, f.commits, f.rollbacks, f.created, names)
	}
	if want := nameFixtureBEEF(t, names); !reflect.DeepEqual(reply, want) {
		t.Fatalf("BEEF changed from the eligible-only batch: %+v", reply)
	}
}

func TestEngineAdvertisementNamesFilterBeforeMint(t *testing.T) {
	f := newAdvertNameFixture(t)
	var logs bytes.Buffer
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(logger) })
	eng := engine.NewEngine(&engine.Config{
		HostingURL: "https://node.example", Advertiser: f.adv,
		Managers:       map[string]engine.TopicManager{"tm_ship": nil, "tm_example": nil, "tm_x1": nil},
		LookupServices: map[string]engine.LookupService{"ls_ship": nil, "ls_example": nil, "ls_x1": nil},
	})
	if err := eng.SyncAdvertisements(t.Context()); err != nil {
		t.Fatal(err)
	}
	eligible := slices.DeleteFunc(slices.Clone(f.adv.incoming[0]), func(name string) bool { return strings.HasSuffix(name, "x1") })
	if !slices.Equal(slices.Sorted(slices.Values(eligible)), []string{"SHIP:tm_example", "SHIP:tm_ship", "SLAP:ls_example", "SLAP:ls_ship"}) {
		t.Fatalf("engine input = %v", f.adv.incoming)
	}
	for _, name := range eligible {
		protocol, topic, _ := strings.Cut(name, ":")
		p := overlay.Protocol(protocol)
		f.adv.current[p] = append(f.adv.current[p], &advertiser.Advertisement{Protocol: p, TopicOrService: topic, Domain: eng.HostingURL})
	}
	gateChecks, trips := f.gateChecks, f.trips
	f.gate.noteFunding(true, true)
	mintState := f.gate.st
	if err := eng.SyncAdvertisements(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tm_x1", "ls_x1"} {
		if got := strings.Count(logs.String(), `level=WARN msg="name is outside the canonical SHIP/SLAP discovery grammar" name=`+name); got != 1 {
			t.Errorf("warnings for %s = %d, want one", name, got)
		}
	}
	if len(f.adv.errors) != 2 || f.adv.errors[1] == nil ||
		!slices.Equal(f.adv.incoming[1], []string{"SHIP:tm_x1", "SLAP:ls_x1"}) ||
		len(f.adv.replies[1].Beef) != 0 || f.gateChecks != gateChecks || f.trips != trips ||
		!reflect.DeepEqual(f.gate.st, mintState) || !f.gate.fundingUnavailable || !f.gate.fundingUnconfirmed {
		t.Fatalf("ineligible-only cycle touched mint state: incoming=%v errors=%v trips=%d gate=%d", f.adv.incoming, f.adv.errors, f.trips, f.gateChecks)
	}
	f.checkMint(t, 4, eligible, f.adv.replies[0])
}

func TestChosenAdvertisementNamesFilterBeforeMint(t *testing.T) {
	f := newAdvertNameFixture(t)
	f.adv.current[overlay.ProtocolSLAP] = []*advertiser.Advertisement{{Protocol: overlay.ProtocolSLAP, TopicOrService: "ls_old"}}
	gate := newChosenMintGate(nil, nil, f.gate)
	plan := publicationPlan{ship: []string{"tm_bravo", "tm_x1", "tm_alpha"}, slap: []string{"ls_x1", "ls_alpha"}}
	txs, err := chosenAdvertisementTransactions(f.adv, plan, gate)
	if err != nil || len(txs) != 3 || !txs[0].mint || txs[0].protocol != overlay.ProtocolSHIP ||
		!txs[1].mint || txs[1].protocol != overlay.ProtocolSLAP ||
		txs[2].mint || txs[2].protocol != overlay.ProtocolSLAP || len(f.adv.revokeCalls) != 1 ||
		!slices.Equal(f.adv.revokeCalls[0], f.adv.current[overlay.ProtocolSLAP]) {
		t.Fatalf("chosen transactions=%v, revokes=%v, err=%v", txs, f.adv.revokeCalls, err)
	}
	eligible := [][]string{{"SHIP:tm_bravo", "SHIP:tm_alpha"}, {"SLAP:ls_alpha"}}
	if !reflect.DeepEqual(f.created, eligible) || !slices.Equal(f.reserves, []int{2, 1}) ||
		!slices.Equal(f.commits, []int{2, 1}) || len(f.rollbacks) != 0 {
		t.Fatalf("chosen create=%v reserve=%v commit=%v rollback=%v", f.created, f.reserves, f.commits, f.rollbacks)
	}
	for i, names := range eligible {
		if want := nameFixtureBEEF(t, names); !reflect.DeepEqual(txs[i].tagged, want) {
			t.Errorf("chosen %s BEEF changed from the eligible-only batch: %+v", txs[i].protocol, txs[i].tagged)
		}
	}
}

func TestEngineAdvertisementRevokesExactUnhostedSetWithDigitName(t *testing.T) {
	f := newAdvertNameFixture(t)
	eng := engine.NewEngine(&engine.Config{
		HostingURL: "https://node.example", Advertiser: f.adv,
		Managers:       map[string]engine.TopicManager{"tm_keep": nil, "tm_x1": nil},
		LookupServices: map[string]engine.LookupService{"ls_keep": nil},
	})
	keep := &advertiser.Advertisement{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_keep", Domain: eng.HostingURL}
	old := &advertiser.Advertisement{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_old", Domain: eng.HostingURL}
	oldService := &advertiser.Advertisement{Protocol: overlay.ProtocolSLAP, TopicOrService: "ls_old", Domain: eng.HostingURL}
	f.adv.current[overlay.ProtocolSHIP] = []*advertiser.Advertisement{keep, old}
	f.adv.current[overlay.ProtocolSLAP] = []*advertiser.Advertisement{
		{Protocol: overlay.ProtocolSLAP, TopicOrService: "ls_keep", Domain: eng.HostingURL}, oldService,
	}
	if err := eng.SyncAdvertisements(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(f.adv.revokeCalls) != 1 || !slices.Equal(f.adv.revokeCalls[0], []*advertiser.Advertisement{old, oldService}) {
		t.Fatalf("engine revoke selection: %v", f.adv.revokeCalls)
	}
	if len(f.reserves) != 0 || len(f.adv.errors) != 1 || f.adv.errors[0] == nil || errors.Is(f.adv.errors[0], errMintGated) {
		t.Fatalf("unexpected create/reservation on revoke cycle: %v / %v", f.adv.errors, f.reserves)
	}
}

func TestSurplusAndRemovedRevokeExactOutpointsWithDigitName(t *testing.T) {
	const domain = "https://node.example"
	seed := newAdvertSeed(t)
	var revokes [][]transaction.Outpoint
	raw := seed.node(domain, &revokes)
	old := seed.mint(raw, overlay.ProtocolSHIP, "tm_keep")
	seed.mint(raw, overlay.ProtocolSHIP, "tm_keep")
	removedManager := seed.mint(raw, overlay.ProtocolSHIP, "tm_removed")
	removedService := seed.mint(raw, overlay.ProtocolSLAP, "ls_removed")
	eng := seedEngine(raw, domain, []string{"tm_keep", "tm_removed", "tm_x1"}, []string{"ls_removed"})

	root := t.TempDir()
	dir := filepath.Join(root, "topics")
	if _, _, err := operations.Add([]byte(declarationWithNames("tm_removed", "ls_removed")), dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := operations.Remove("tm_removed", dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, operations.AdvertRetentionFile), retentionFix2Record(t, []operations.AdvertNames{}), 0o600); err != nil {
		t.Fatal(err)
	}
	var bootErr error
	limited := limitChosenAdvertiser(raw, goodneighbour.NewState(goodneighbour.Limits{AdvertMintsPerDay: 1}, nil)).(limitedAdvertiser)
	reservations := 0
	limited.reserve = func(n int) bool { reservations += n; return false }
	eng.Advertiser = retainDeclaredAdverts(limited, root, hostedAdvertNames(eng), &bootErr)
	if err := eng.SyncAdvertisements(t.Context()); err != nil || len(revokes) != 0 || reservations != 0 {
		t.Fatalf("engine cycle: %v, revokes=%v reservations=%d", err, revokes, reservations)
	}
	if err := revokeSurplusAdvertisements(t.Context(), eng, nil); !errors.Is(err, errSeedRevoke) {
		t.Fatalf("surplus/removed withdrawal: %v", err)
	}
	if len(revokes) != 1 || !slices.Equal(sortedOutpoints(revokes[0]), outpointStrings(old, removedManager, removedService)) || reservations != 0 {
		t.Fatalf("surplus/removed revokes=%v reservations=%d", revokes, reservations)
	}
}

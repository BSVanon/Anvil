package main

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sort"
	"testing"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func sortedOutpoints(in []transaction.Outpoint) []string {
	out := make([]string, 0, len(in))
	for _, op := range in {
		out = append(out, op.String())
	}
	sort.Strings(out)
	return out
}

func outpointStrings(in ...transaction.Outpoint) []string { return sortedOutpoints(in) }

// TestDefaultPathRevokesOnlyTheUnhostedOwnAdvert runs the engine's own
// reconciliation, then the surplus step, over real library-admitted adverts.
// Hosted names (a built-in-style and a declared one, plus a service) keep their
// adverts; only the unhosted own adverts are spent, in one transaction. An
// advert under an old domain and another identity's adverts are untouched.
func TestDefaultPathRevokesOnlyTheUnhostedOwnAdvert(t *testing.T) {
	const domain, oldDomain = "https://node.example", "https://old.example"
	seed := newAdvertSeed(t)
	var revokes [][]transaction.Outpoint
	own := seed.node(domain, &revokes)
	seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	seed.mint(own, overlay.ProtocolSHIP, "tm_declared")
	seed.mint(own, overlay.ProtocolSLAP, "ls_alpha")
	goneShip := seed.mint(own, overlay.ProtocolSHIP, "tm_gone")
	goneSlap := seed.mint(own, overlay.ProtocolSLAP, "ls_gone")
	var otherRevokes [][]transaction.Outpoint
	seed.mint(seed.node(oldDomain, &otherRevokes), overlay.ProtocolSHIP, "tm_gone")
	other := seed.node(domain, &otherRevokes)
	seed.mint(other, overlay.ProtocolSHIP, "tm_gone")
	seed.mint(other, overlay.ProtocolSHIP, "tm_alpha")

	eng := seedEngine(own, domain, []string{"tm_alpha", "tm_declared"}, []string{"ls_alpha"})
	if err := eng.SyncAdvertisements(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := revokeSurplusAdvertisements(context.Background(), eng, nil); err != nil {
		t.Fatal(err)
	}
	if len(revokes) != 1 {
		t.Fatalf("revoke transactions = %d, want 1", len(revokes))
	}
	if got, want := sortedOutpoints(revokes[0]), outpointStrings(goneShip, goneSlap); !reflect.DeepEqual(got, want) {
		t.Fatalf("revoked = %v, want only the unhosted own adverts %v", got, want)
	}
	if len(otherRevokes) != 0 {
		t.Fatal("another node was asked to revoke")
	}
}

// TestSurplusOwnDuplicatesAreRevokedNewestKept: three own adverts for one
// hosted topic leave the newest. Another identity's duplicates and an old
// domain's are untouched, and once the revoked adverts are spent nothing is
// counted as a duplicate.
func TestSurplusOwnDuplicatesAreRevokedNewestKept(t *testing.T) {
	const domain, oldDomain = "https://node.example", "https://old.example"
	seed := newAdvertSeed(t)
	var revokes, otherRevokes [][]transaction.Outpoint
	own := seed.node(domain, &revokes)
	first := seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	second := seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	newest := seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	other := seed.node(domain, &otherRevokes)
	for i := 0; i < 3; i++ {
		seed.mint(other, overlay.ProtocolSHIP, "tm_alpha")
	}
	old := seed.node(oldDomain, &otherRevokes)
	seed.mint(old, overlay.ProtocolSHIP, "tm_alpha")
	seed.mint(old, overlay.ProtocolSHIP, "tm_alpha")

	_, before, err := currentAdvertisementOutputs(own, overlay.ProtocolSHIP, "tm_ship")
	if err != nil || before != 2 {
		t.Fatalf("duplicates before = %d, %v; want 2", before, err)
	}
	eng := seedEngine(own, domain, []string{"tm_alpha"}, nil)
	if err := revokeSurplusAdvertisements(context.Background(), eng, nil); !errors.Is(err, errSeedRevoke) {
		t.Fatalf("surplus step error = %v, want the recorded refusal", err)
	}
	if len(revokes) != 1 || len(otherRevokes) != 0 {
		t.Fatalf("revoke transactions own=%d other=%d, want 1 and 0", len(revokes), len(otherRevokes))
	}
	if got, want := sortedOutpoints(revokes[0]), outpointStrings(first, second); !reflect.DeepEqual(got, want) {
		t.Fatalf("revoked = %v, want the two older %v (newest %s kept)", got, want, newest.String())
	}
	for _, op := range revokes[0] {
		op := op
		if err := seed.shipLookup.OutputSpent(context.Background(), &engine.OutputSpent{Outpoint: &op, Topic: "tm_ship"}); err != nil {
			t.Fatal(err)
		}
	}
	_, after, err := currentAdvertisementOutputs(own, overlay.ProtocolSHIP, "tm_ship")
	if err != nil || after != 0 {
		t.Fatalf("duplicates after = %d, %v; want 0", after, err)
	}
	if again, err := own.SurplusAdvertisements(overlay.ProtocolSHIP, func(string) bool { return true }); err != nil || len(again) != 0 {
		t.Fatalf("surplus after revoke = %v, %v", again, err)
	}
}

// TestSurplusAndStaleShareOneRevokePerProtocolOnPublishTopics: on the
// publish_topics path the surplus joins the stale advert in the one revoke set.
func TestSurplusAndStaleShareOneRevokePerProtocolOnPublishTopics(t *testing.T) {
	const domain = "https://node.example"
	seed := newAdvertSeed(t)
	var revokes [][]transaction.Outpoint
	own := seed.node(domain, &revokes)
	first := seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	seed.mint(own, overlay.ProtocolSHIP, "tm_alpha") // newest, kept
	gone := seed.mint(own, overlay.ProtocolSHIP, "tm_gone")
	plan := publicationPlan{ship: []string{"tm_alpha"}}

	create, revoke, err := chosenAdvertisementChanges(own, overlay.ProtocolSHIP, plan)
	if err != nil || len(create) != 0 || len(revoke) != 2 {
		t.Fatalf("changes = %d create, %d revoke, %v", len(create), len(revoke), err)
	}
	_, _ = chosenAdvertisementTransactions(own, plan, nil)
	if len(revokes) != 1 {
		t.Fatalf("revoke transactions = %d, want 1 for SHIP (and none for SLAP)", len(revokes))
	}
	if got, want := sortedOutpoints(revokes[0]), outpointStrings(first, gone); !reflect.DeepEqual(got, want) {
		t.Fatalf("revoked = %v, want %v", got, want)
	}
	var _ federation.SurplusFinder = own
}

// TestSyncCycleRunsTheSurplusStep: the cycle itself, not only the step, spends
// the duplicates. A revoke the wallet cannot build is returned, but the cycle
// still reconciles: the doctor duplicate count is the real one, not zero.
func TestSyncCycleRunsTheSurplusStep(t *testing.T) {
	const domain = "https://node.example"
	seed := newAdvertSeed(t)
	var revokes [][]transaction.Outpoint
	own := seed.node(domain, &revokes)
	first := seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	eng := seedEngine(own, domain, []string{"tm_alpha"}, nil)
	eng.Storage = seed.store
	state := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	if err := syncAdvertisementsOnce(context.Background(), eng, slog.Default(), state); !errors.Is(err, errSeedRevoke) {
		t.Fatalf("cycle error = %v, want the recorded refusal", err)
	}
	if len(revokes) != 1 || !reflect.DeepEqual(sortedOutpoints(revokes[0]), outpointStrings(first)) {
		t.Fatalf("revokes = %v, want the older duplicate only", revokes)
	}
	if got := state.Snapshot().DuplicateAdverts; got != 1 {
		t.Fatalf("duplicate adverts after a failed surplus revoke = %d, want 1 (reconcile must still run)", got)
	}
}

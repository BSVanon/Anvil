package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// F1: SHIP and SLAP are both needed in one chosen cycle. Both are created, the
// next cycle sees the pending rule, and the gate logs one state line in all.
func TestChosenCycleCreatesBothProtocolsThenNextCycleWaits(t *testing.T) {
	f := newMintFixture(t, "")
	state := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	adv, walletCalls := newLimitedChosenFixture(state, nil)
	var n uint64
	adv.limited.mint = f.gate
	adv.limited.create = func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
		*walletCalls++
		n++
		tagged, _ := mintBeef(t, n)
		return tagged, nil
	}
	plan := publicationPlan{ship: []string{"tm_a"}, slap: []string{"ls_a"}}
	gate := newChosenMintGate(state, nil, f.gate)

	txs, err := chosenAdvertisementTransactions(adv, plan, gate)
	if err != nil || *walletCalls != 2 || len(txs) != 2 || len(f.gate.st.Mints) != 2 {
		t.Fatalf("first cycle: err=%v creates=%d txs=%d mints=%d", err, *walletCalls, len(txs), len(f.gate.st.Mints))
	}
	if f.logs.Len() != 0 {
		t.Fatalf("the gate logged inside a cycle that created:\n%s", f.logs.String())
	}

	f.advance(time.Minute)
	txs, err = chosenAdvertisementTransactions(adv, plan, gate)
	if err != nil || *walletCalls != 2 || len(txs) != 0 {
		t.Fatalf("next cycle: err=%v creates=%d txs=%d, want the pending rule to hold", err, *walletCalls, len(txs))
	}
	chosenAdvertisementTransactions(adv, plan, gate)
	if got := strings.Count(f.logs.String(), "advertisement mints"); got != 1 {
		t.Fatalf("state lines = %d, want 1:\n%s", got, f.logs.String())
	}
}

// A granted cycle still stops when repair turns active part-way.
func TestChosenCycleStopsWhenRepairStartsMidCycle(t *testing.T) {
	f := newMintFixture(t, "")
	state := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	adv, walletCalls := newLimitedChosenFixture(state, nil)
	adv.limited.mint = f.gate
	adv.limited.create = func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
		*walletCalls++
		f.repair = true
		tagged, _ := mintBeef(t, uint64(*walletCalls))
		return tagged, nil
	}
	plan := publicationPlan{ship: []string{"tm_a"}, slap: []string{"ls_a"}}
	txs, _ := chosenAdvertisementTransactions(adv, plan, newChosenMintGate(state, nil, f.gate))
	if *walletCalls != 1 || len(txs) != 1 {
		t.Fatalf("repair mid-cycle: creates=%d txs=%d, want 1", *walletCalls, len(txs))
	}
}

// The set judges all of a cycle's mints: any pending blocks, any failure counts
// once, and wallet completion alone does not reset the storage backoff.
func TestMintGateJudgesEveryMintOfTheCycle(t *testing.T) {
	f := newMintFixture(t, "")
	f.gate.RecordCreateFailure()
	f.advance(24 * time.Hour)
	if err := f.gate.Allow(); err != nil {
		t.Fatal(err)
	}
	a, b := f.mint(1), f.mint(2)
	f.verdicts[b] = wallet.TxVerdictCompleted // the older mint stays pending
	if err := f.gate.Allow(); !errors.Is(err, errMintGated) || f.gate.st.Streak != 1 {
		t.Fatalf("one pending mint: err=%v streak=%d", err, f.gate.st.Streak)
	}
	f.verdicts[a] = wallet.TxVerdictCompleted
	if err := f.gate.Allow(); err != nil || f.gate.st.Streak != 1 {
		t.Fatalf("all completed: err=%v streak=%d", err, f.gate.st.Streak)
	}
	f.gate.RecordSubmitSuccess(a)
	if f.gate.st.Streak != 0 {
		t.Fatalf("stored advert did not clear streak: %d", f.gate.st.Streak)
	}

	g := newMintFixture(t, "")
	g.gate.Allow()
	c, d := g.mint(3), g.mint(4)
	g.verdicts[c], g.verdicts[d] = wallet.TxVerdictFailed, wallet.TxVerdictFailed
	g.gate.Allow()
	g.gate.Allow()
	if g.gate.st.Streak != 1 {
		t.Fatalf("two failed mints of one cycle: streak=%d, want 1", g.gate.st.Streak)
	}
	h := newMintFixture(t, "")
	h.gate.Allow()
	e, k := h.mint(5), h.mint(6)
	h.verdicts[e], h.verdicts[k] = wallet.TxVerdictCompleted, wallet.TxVerdictFailed
	h.gate.Allow()
	if h.gate.st.Streak != 1 {
		t.Fatalf("one failed, one completed: streak=%d, want 1", h.gate.st.Streak)
	}
}

// F2: an advert under another domain does not hide a failed new mint.
func TestConfirmLegacySubmitMatchesTheEnginesDomain(t *testing.T) {
	f := newMintFixture(t, "")
	data := []*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_a"}}
	find := func(domain string) func(overlay.Protocol) ([]*advertiser.Advertisement, error) {
		return func(p overlay.Protocol) ([]*advertiser.Advertisement, error) {
			if p != overlay.ProtocolSHIP {
				return nil, nil
			}
			return []*advertiser.Advertisement{{Protocol: p, TopicOrService: "tm_a", Domain: domain}}, nil
		}
	}
	f.gate.Allow()
	tagged, _ := mintBeef(t, 1)
	f.gate.RecordCreate(tagged, data)
	f.gate.ConfirmLegacySubmit("https://new.example", find("https://old.example"))
	if f.gate.st.Streak != 1 {
		t.Fatalf("old-domain advert hid the failed mint: streak=%d", f.gate.st.Streak)
	}
	f.advance(24 * time.Hour)
	f.gate.Allow()
	tagged, _ = mintBeef(t, 2)
	f.gate.RecordCreate(tagged, data)
	f.gate.ConfirmLegacySubmit("https://new.example", find("https://new.example"))
	if f.gate.st.Streak != 0 {
		t.Fatalf("present advert did not clear streak: streak=%d", f.gate.st.Streak)
	}
}

// F3: a sync that errors still leaves the expectation judged or cleared.
func TestSyncErrorLeavesNoStaleExpectation(t *testing.T) {
	f := newMintFixture(t, "")
	f.gate.Allow()
	f.mint(1)
	if len(f.gate.expect) == 0 {
		t.Fatal("fixture left no expectation")
	}
	// The advertiser cannot list adverts, so the engine's sync returns an error.
	eng := &engine.Engine{Advertiser: limitedAdvertiser{mint: f.gate}}
	if err := syncAdvertisementsOnce(t.Context(), eng, nil); err == nil {
		t.Fatal("the sync was expected to fail")
	}
	if len(f.gate.expect) != 0 {
		t.Fatalf("a failed sync left %d expected adverts for a later cycle", len(f.gate.expect))
	}
	if f.gate.st.Streak != 0 {
		t.Fatalf("a lookup that could not tell counted a failure: streak=%d", f.gate.st.Streak)
	}
}

// NIT: a state written under a clock that ran ahead cannot block longer than
// the cap.
func TestMintGateLoadClampsTimesToTheCap(t *testing.T) {
	dir := t.TempDir()
	f := newMintFixture(t, dir)
	future := f.clock.Add(100 * time.Hour)
	st := mintState{Streak: 5, NextAllowed: future, Mints: []mintRec{{TxID: "aa", At: future}}}
	if err := saveMintState(filepath.Join(dir, mintStateFile), st); err != nil {
		t.Fatal(err)
	}
	g := f.open()
	if !g.st.NextAllowed.Equal(f.clock.Add(mintBackoffCap)) {
		t.Fatalf("next allowed = %v, want now + cap", g.st.NextAllowed.Sub(f.clock))
	}
	if g.st.Mints[0].At.After(f.clock) {
		t.Fatal("a mint time in the future was kept")
	}
	f.clock = f.clock.Add(mintBackoffCap)
	g.now = func() time.Time { return f.clock }
	if err := g.Allow(); err != nil {
		t.Fatalf("still blocked after the cap: %v", err)
	}
}

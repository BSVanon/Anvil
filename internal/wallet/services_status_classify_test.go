package wallet

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// B1, R3: every ARC status in the mapping table (services_status_probe.go).
// With WhatsOnChain positively not knowing the tx, only a sighting is
// "known", and every other status, REJECTED and UNKNOWN included, is an
// error: an ARC record is never a not-found. With WhatsOnChain sighting the
// tx, every ARC status is "known".
func TestStatusARCClassification(t *testing.T) {
	sightings := []string{"MINED", "IMMUTABLE", "CONFIRMED", "SEEN_ON_NETWORK",
		"SEEN_MULTIPLE_NODES", "SEEN_ON_MULTIPLE_NODES", "STUMP_PROCESSING"}
	unsettled := []string{"REJECTED", "UNKNOWN", "QUEUED", "RECEIVED", "STORED",
		"ANNOUNCED_TO_NETWORK", "REQUESTED_BY_NETWORK", "SENT_TO_NETWORK",
		"ACCEPTED_BY_NETWORK", "SEEN_IN_ORPHAN_MEMPOOL", "DOUBLE_SPEND_ATTEMPTED",
		"MINED_IN_STALE_BLOCK", "PENDING_RETRY", "SOME_FUTURE_STATUS", "seen_on_network", ""}

	svc := tmpServices(t)
	evidence := newFakeEvidence()
	svc.setChainEvidence(evidence)
	check := func(status string, woc spv.TxSourceAnswer, want string, wantDepth *int) {
		t.Helper()
		txid := statusTestTx(t, 100).TxID().String()
		evidence.set(txid, arcSaid(status), woc)
		if want == "" {
			if err := requireStatusError(t, svc, txid); !errors.Is(err, errStatusUnsettled) {
				t.Fatalf("ARC %q: error %v, want unsettled", status, err)
			}
			return
		}
		requireStatusDetail(t, svc, txid, want, wantDepth)
	}
	for _, status := range sightings {
		check(status, wocNotFound(), "known", intPtr(0))
	}
	for _, status := range unsettled {
		check(status, wocNotFound(), "", nil)
	}
	for _, status := range append(sightings, unsettled...) {
		check(status, wocSaw(), "known", intPtr(0))
	}
}

// R3: a REJECTED or UNKNOWN record (the BSV broadcaster's "no network
// verdict" and "parent rejected" both arrive as UNKNOWN) is neither a
// sighting nor a not-found. It can never make the double-spend re-check
// promote a tx, and it can never read as "unknown" to UnFail or status
// synchronization: with WhatsOnChain's 404 or a WhatsOnChain fault it is an
// error, and MerklePath cannot claim not-found.
func TestStatusRejectedNeverKnown(t *testing.T) {
	for _, status := range []string{"REJECTED", "UNKNOWN"} {
		if got := arcStatusEvidence(status); got != evidenceUnsettled {
			t.Fatalf("ARC %s classified %d, want unsettled", status, got)
		}
		svc := tmpServices(t)
		evidence := newFakeEvidence()
		svc.setChainEvidence(evidence)
		txid := statusTestTx(t, 101).TxID().String()
		for _, woc := range []spv.TxSourceAnswer{wocNotFound(), sourceFault(spv.BEEFSourceWoC, "WoC returned 503")} {
			evidence.set(txid, arcSaid(status), woc)
			if err := requireStatusError(t, svc, txid); !errors.Is(err, errStatusUnsettled) {
				t.Fatalf("ARC %s with WoC %+v: error %v, want unsettled", status, woc, err)
			}
			_, err := svc.MerklePath(context.Background(), txid)
			requireNotNotFound(t, err)
		}
	}
}

// R6: an answer that names a block but is not a sighting is never a
// not-found. A REJECTED or UNKNOWN record carrying a block hash, with no
// proof to be had, is an error; so is a source's not-found that still names
// a block, which only the block guard in answerEvidence keeps from reading
// as "unknown".
func TestStatusNonSightingBlockIsNeverNotFound(t *testing.T) {
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	evidence.fetchErr = errors.New("no confirmed proof")
	svc.setChainEvidence(evidence)
	cases := [][]spv.TxSourceAnswer{
		{{Source: spv.BEEFSourceARC, Found: true, Status: "REJECTED", BlockEvidence: true}, wocNotFound()},
		{{Source: spv.BEEFSourceARC, Found: true, Status: "UNKNOWN", BlockEvidence: true}, wocNotFound()},
		{{Source: spv.BEEFSourceARC, BlockEvidence: true}, wocNotFound()},
		{arcNotFound(), {Source: spv.BEEFSourceWoC, BlockEvidence: true}},
		{arcNotFound(), {Source: spv.BEEFSourceWoC, Mined: true, BlockHeight: 9}},
	}
	for i, answers := range cases {
		txid := statusTestTx(t, uint64(110+i)).TxID().String()
		evidence.set(txid, answers...)
		if err := requireStatusError(t, svc, txid); !errors.Is(err, errStatusUnsettled) {
			t.Fatalf("case %d: status error %v, want unsettled", i, err)
		}
		_, err := svc.MerklePath(context.Background(), txid)
		requireNotNotFound(t, err)
	}
	for _, answer := range []spv.TxSourceAnswer{cases[2][0], cases[3][1], cases[4][1]} {
		if got := answerEvidence(answer); got != evidenceUnsettled {
			t.Fatalf("answer %+v classified %d, want unsettled", answer, got)
		}
	}
}

// I1: one source's sighting outweighs another's fault for the status, but
// MerklePath still cannot claim not-found, since the faulted source might
// have named a block.
func TestStatusSightingOutweighsAFault(t *testing.T) {
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	svc.setChainEvidence(evidence)
	pairs := [][]spv.TxSourceAnswer{
		{arcSaid("SEEN_ON_NETWORK"), sourceFault(spv.BEEFSourceWoC, "WoC returned 429")},
		{sourceFault(spv.BEEFSourceARC, "ARC returned 500"), wocSaw()},
	}
	for _, answers := range pairs {
		txid := statusTestTx(t, 102).TxID().String()
		evidence.set(txid, answers...)
		requireStatusDetail(t, svc, txid, "known", intPtr(0))
		_, err := svc.MerklePath(context.Background(), txid)
		requireNotNotFound(t, err)
	}
}

// A block named by an answer that is not a sighting (a stale block) triggers
// a proof fetch; with no proof to be had, the tx is neither known nor unknown.
func TestStatusBlockFromNonSightingIsAnError(t *testing.T) {
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	evidence.fetchErr = errors.New("no confirmed proof")
	svc.setChainEvidence(evidence)
	txid := statusTestTx(t, 103).TxID().String()
	evidence.set(txid, spv.TxSourceAnswer{Source: spv.BEEFSourceARC, Found: true,
		Status: "MINED_IN_STALE_BLOCK", BlockHeight: 5, BlockEvidence: true}, wocNotFound())
	if err := requireStatusError(t, svc, txid); !errors.Is(err, errStatusUnsettled) {
		t.Fatalf("status error %v, want unsettled", err)
	}
	_, err := svc.MerklePath(context.Background(), txid)
	requireNotNotFound(t, err)
	if !errors.Is(err, errProofUnavailable) {
		t.Fatalf("merkle path error %v, want proof unavailable", err)
	}
	if _, fetches := evidence.counts(); fetches == 0 {
		t.Fatal("the named block never triggered a proof fetch")
	}
}

// A cancelled context is an error from both methods before any probe.
func TestStatusCancelledContext(t *testing.T) {
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	svc.setChainEvidence(evidence)
	txid := statusTestTx(t, 104).TxID().String()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result, err := svc.GetStatusForTxIDs(ctx, []string{txid}); !errors.Is(err, context.Canceled) || result != nil {
		t.Fatalf("status = %+v, %v; want a cancellation error", result, err)
	}
	_, err := svc.MerklePath(ctx, txid)
	requireNotNotFound(t, err)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("merkle path error %v, want a cancellation", err)
	}
	if probes, _ := evidence.counts(); probes != 0 {
		t.Fatalf("probed upstream %d times on a cancelled context", probes)
	}
}

// The override answers first, before any probe (this one would say "known").
// Its "unknown" and "known" verdicts answer even over a stored proof that
// fails the check, with TxID the normalised key. Its "mined" verdict does
// not: a stored proof that fails the check against local headers is an
// error, even when the override says mined.
func TestStatusOverrideWinsOverProbe(t *testing.T) {
	fx := newMinedFixture(t, true)
	storeStatusBEEF(t, fx.svc, fx.beef)
	evidence := newFakeEvidence()
	evidence.set(fx.txid, arcSaid("SEEN_ON_NETWORK"), wocSaw())
	fx.svc.setChainEvidence(evidence)
	requireStatusError(t, fx.svc, fx.txid) // the refused stored proof

	fx.svc.SetStatusOverride(statusVerdicts{fx.txid: {TxID: "something else", Status: "unknown"}})
	requireStatusDetail(t, fx.svc, strings.ToUpper(fx.txid), "unknown", nil)
	fx.svc.SetStatusOverride(statusVerdicts{fx.txid: {Status: "known", Depth: intPtr(0)}})
	requireStatusDetail(t, fx.svc, fx.txid, "known", intPtr(0))
	fx.svc.SetStatusOverride(statusVerdicts{fx.txid: {Status: "mined", Depth: intPtr(7)}})
	if err := requireStatusError(t, fx.svc, fx.txid); !errors.Is(err, errProofRefused) {
		t.Fatalf("mined override over a refused stored proof: error %v, want the refusal", err)
	}
	if probes, fetches := evidence.counts(); probes != 0 || fetches != 0 {
		t.Fatalf("probed %d and fetched %d times past the override", probes, fetches)
	}
}

// A txid the override does not cover, or a removed override, falls through
// to the normal answer.
func TestStatusOverrideFallsThrough(t *testing.T) {
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	svc.setChainEvidence(evidence)
	covered, other := statusTestTx(t, 105).TxID().String(), statusTestTx(t, 106).TxID().String()
	evidence.set(covered, arcSaid("SEEN_ON_NETWORK"), wocSaw())
	evidence.set(other, arcSaid("SEEN_ON_NETWORK"), wocSaw())

	svc.SetStatusOverride(statusVerdicts{covered: {Status: "unknown"}})
	requireStatusDetail(t, svc, other, "known", intPtr(0))
	if probes, _ := evidence.counts(); probes != 1 {
		t.Fatalf("probes=%d, want 1 for the uncovered txid", probes)
	}
	svc.SetStatusOverride(nil)
	requireStatusDetail(t, svc, covered, "known", intPtr(0))
	if probes, _ := evidence.counts(); probes != 2 {
		t.Fatalf("probes=%d, want 2 once the override is removed", probes)
	}
}

// NodeWallet.SetStatusOverride delegates to its services; nil receivers are
// harmless.
func TestStatusOverrideNodeWalletDelegates(t *testing.T) {
	svc := tmpServices(t)
	nw := &NodeWallet{services: svc}
	nw.SetStatusOverride(statusVerdicts{})
	if svc.statusOverride.Load() == nil {
		t.Fatal("the wallet did not set its services' override")
	}
	nw.SetStatusOverride(nil)
	if svc.statusOverride.Load() != nil {
		t.Fatal("the wallet did not remove its services' override")
	}
	var nilWallet *NodeWallet
	nilWallet.SetStatusOverride(statusVerdicts{})
	(&NodeWallet{}).SetStatusOverride(statusVerdicts{})
	var nilServices *AnvilServices
	nilServices.SetStatusOverride(statusVerdicts{})
}

// Setting and removing the override while status calls run is race-free, and
// every call answers either the override's verdict or the probe's.
func TestStatusOverrideConcurrentSet(t *testing.T) {
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	svc.setChainEvidence(evidence)
	txid := statusTestTx(t, 107).TxID().String()
	evidence.set(txid, arcSaid("SEEN_ON_NETWORK"), wocSaw())
	unknown, known := wdk.ResultStatusForTxIDNotFound.String(), wdk.ResultStatusForTxIDKnown.String()
	verdicts := statusVerdicts{txid: {Status: unknown}}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if i%2 == 0 {
				svc.SetStatusOverride(verdicts)
			} else {
				svc.SetStatusOverride(nil)
			}
		}
	}()
	failures := make(chan string, 1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			result, err := svc.GetStatusForTxIDs(context.Background(), []string{txid})
			if err != nil {
				failures <- err.Error()
				return
			}
			if got := result.Results[0].Status; got != unknown && got != known {
				failures <- "status " + got
				return
			}
		}
	}()
	wg.Wait()
	close(failures)
	if failure, ok := <-failures; ok {
		t.Fatalf("a status call during override changes failed: %s", failure)
	}
}

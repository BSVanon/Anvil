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

// B1: every ARC status in the mapping table (services_status_probe.go). With
// WhatsOnChain positively not knowing the tx, only a sighting is "known",
// REJECTED and UNKNOWN are "unknown", and every other status is an error.
// With WhatsOnChain sighting the tx, every ARC status is "known".
func TestStatusARCClassification(t *testing.T) {
	sightings := []string{"MINED", "IMMUTABLE", "CONFIRMED", "SEEN_ON_NETWORK",
		"SEEN_MULTIPLE_NODES", "SEEN_ON_MULTIPLE_NODES", "STUMP_PROCESSING"}
	notFound := []string{"REJECTED", "UNKNOWN"}
	unsettled := []string{"QUEUED", "RECEIVED", "STORED", "ANNOUNCED_TO_NETWORK",
		"REQUESTED_BY_NETWORK", "SENT_TO_NETWORK", "ACCEPTED_BY_NETWORK",
		"SEEN_IN_ORPHAN_MEMPOOL", "DOUBLE_SPEND_ATTEMPTED", "MINED_IN_STALE_BLOCK",
		"PENDING_RETRY", "SOME_FUTURE_STATUS", "seen_on_network", ""}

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
	for _, status := range notFound {
		check(status, wocNotFound(), "unknown", nil)
	}
	for _, status := range unsettled {
		check(status, wocNotFound(), "", nil)
	}
	for _, status := range append(append(sightings, notFound...), unsettled...) {
		check(status, wocSaw(), "known", intPtr(0))
	}
}

// B1: a REJECTED or UNKNOWN record is never a sighting, so it can never make
// the double-spend re-check promote a tx; with another source faulted it is
// an error, not "unknown".
func TestStatusRejectedNeverKnown(t *testing.T) {
	for _, status := range []string{"REJECTED", "UNKNOWN"} {
		if got := arcStatusEvidence(status); got != evidenceNotFound {
			t.Fatalf("ARC %s classified %d, want not found", status, got)
		}
		svc := tmpServices(t)
		evidence := newFakeEvidence()
		svc.setChainEvidence(evidence)
		txid := statusTestTx(t, 101).TxID().String()
		evidence.set(txid, arcSaid(status), wocNotFound())
		requireStatusDetail(t, svc, txid, "unknown", nil)
		evidence.set(txid, arcSaid(status), sourceFault(spv.BEEFSourceWoC, "WoC returned 503"))
		requireStatusError(t, svc, txid)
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

// The override answers first: before a stored proof is read (this one would
// be refused) and before any probe (this one would say "known"). Its detail
// is returned as given, except that TxID is the normalised key.
func TestStatusOverrideWinsOverProbe(t *testing.T) {
	fx := newMinedFixture(t, true)
	storeStatusBEEF(t, fx.svc, fx.beef)
	evidence := newFakeEvidence()
	evidence.set(fx.txid, arcSaid("SEEN_ON_NETWORK"), wocSaw())
	fx.svc.setChainEvidence(evidence)
	requireStatusError(t, fx.svc, fx.txid) // the refused stored proof

	fx.svc.SetStatusOverride(statusVerdicts{fx.txid: {TxID: "something else", Status: "unknown"}})
	requireStatusDetail(t, fx.svc, strings.ToUpper(fx.txid), "unknown", nil)
	fx.svc.SetStatusOverride(statusVerdicts{fx.txid: {Status: "mined", Depth: intPtr(7)}})
	requireStatusDetail(t, fx.svc, fx.txid, "mined", intPtr(7))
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

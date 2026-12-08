package wallet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// T-0.1: a proof this node holds is returned with the block named from local
// headers, without asking upstream.
func TestMerklePathVerifiedLocalProof(t *testing.T) {
	fx := newMinedFixture(t, false)
	storeStatusBEEF(t, fx.svc, fx.beef)
	result, err := fx.svc.MerklePath(context.Background(), strings.ToUpper(fx.txid))
	if err != nil {
		t.Fatal(err)
	}
	header, err := fx.svc.ChainHeaderByHeight(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if result.MerklePath == nil || result.BlockHeader == nil {
		t.Fatalf("missing proof or header: %+v", result)
	}
	if got := result.BlockHeader; got.Height != 1 || got.Hash != header.Hash || got.MerkleRoot != header.MerkleRoot {
		t.Fatalf("block header %+v, want height 1 hash %s root %s", got, header.Hash, header.MerkleRoot)
	}
	requireStatusDetail(t, fx.svc, fx.txid, "mined", intPtr(1))
}

// T-0.2: a proof whose root is not the local header's root at a height this
// node has is refused as an error, never as not-found and never as "known",
// whether it is held locally or fetched.
func TestMerklePathRefusesForgedRoot(t *testing.T) {
	t.Run("local proof", func(t *testing.T) {
		fx := newMinedFixture(t, true)
		storeStatusBEEF(t, fx.svc, fx.beef)
		_, err := fx.svc.MerklePath(context.Background(), fx.txid)
		requireNotNotFound(t, err)
		// A stored proof that fails the check is never dropped in favour of
		// a probe, even when the network sees the tx. R8: its status is the
		// bad-stored-proof answer, "known" with no depth, not an error.
		evidence := newFakeEvidence()
		evidence.set(fx.txid, arcSaid("SEEN_ON_NETWORK"), wocSaw())
		fx.svc.setChainEvidence(evidence)
		requireBadProofAnswer(t, fx.svc, fx.txid)
		if probes, _ := evidence.counts(); probes != 0 {
			t.Fatalf("probed upstream %d times past a refused local proof", probes)
		}
	})
	t.Run("fetched proof", func(t *testing.T) {
		fx := newMinedFixture(t, true)
		evidence := newFakeEvidence()
		evidence.set(fx.txid, arcMinedAt(1), wocNotFound())
		evidence.beef[fx.txid] = fx.beef
		fx.svc.setChainEvidence(evidence)
		_, err := fx.svc.MerklePath(context.Background(), fx.txid)
		requireNotNotFound(t, err)
		if !errors.Is(err, errProofRefused) || !strings.Contains(err.Error(), "not the local header root") {
			t.Fatalf("refused for the wrong reason: %v", err)
		}
		if _, fetches := evidence.counts(); fetches == 0 {
			t.Fatal("the forged proof was never fetched")
		}
		// This used to answer "known" at depth 0. A fetched proof that
		// disagrees with a header this node has (height 1 <= tip) is a
		// refusal, so the whole call is an error: only header lag or an
		// unavailable proof may fall back to the sightings.
		if err := requireStatusError(t, fx.svc, fx.txid); !errors.Is(err, errProofRefused) {
			t.Fatalf("status error = %v, want a proof refusal", err)
		}
	})
}

// T-0.2: a path that does not hold the txid, or a BEEF for another
// transaction, proves nothing.
func TestMerklePathRefusesProofOfAnotherTx(t *testing.T) {
	fx := newMinedFixture(t, false)
	other := statusTestTx(t, 2)
	if _, err := verifiedPath(context.Background(), fx.svc.headerStore, other.TxID(), fx.path); !errors.Is(err, errProofRefused) {
		t.Fatalf("a path without the txid: %v, want a refusal", err)
	}
	otherTxID := other.TxID().String()
	evidence := newFakeEvidence()
	evidence.set(otherTxID, arcMinedAt(1), wocSaw())
	evidence.beef[otherTxID] = fx.beef // a valid proof, of fx.tx
	fx.svc.setChainEvidence(evidence)
	_, err := fx.svc.MerklePath(context.Background(), otherTxID)
	requireNotNotFound(t, err)
	if !strings.Contains(err.Error(), "different transaction") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
	requireStatusError(t, fx.svc, otherTxID)
}

// T-0.3: a source fault, no answer, or no evidence source is an error from
// both methods, never not-found or "unknown".
func TestStatusFaultIsNeverNotFound(t *testing.T) {
	txid := statusTestTx(t, 3).TxID().String()
	withAnswers := func(answers ...spv.TxSourceAnswer) func(*AnvilServices) {
		return func(svc *AnvilServices) {
			evidence := newFakeEvidence()
			evidence.set(txid, answers...)
			svc.setChainEvidence(evidence)
		}
	}
	cases := map[string]func(*AnvilServices){
		"no evidence source":        func(*AnvilServices) {},
		"every source faulted":      withAnswers(sourceFault(spv.BEEFSourceARC, "503"), sourceFault(spv.BEEFSourceWoC, "503")),
		"ARC fault, WoC not found":  withAnswers(sourceFault(spv.BEEFSourceARC, "ARC returned 500"), wocNotFound()),
		"WoC fault, ARC not found":  withAnswers(arcNotFound(), sourceFault(spv.BEEFSourceWoC, "WoC returned 429")),
		"no source answered":        withAnswers(),
		"a source this table lacks": withAnswers(spv.TxSourceAnswer{Source: "other", Found: true, Status: "SEEN_ON_NETWORK"}),
		// Only ARC's and WhatsOnChain's own 404s count as not-found.
		"an unknown source's not-found": withAnswers(arcNotFound(), wocNotFound(), spv.TxSourceAnswer{Source: "other"}),
		"probe panics": func(svc *AnvilServices) {
			evidence := newFakeEvidence()
			evidence.probePanic = true
			svc.setChainEvidence(evidence)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			svc := tmpServices(t)
			setup(svc)
			_, err := svc.MerklePath(context.Background(), txid)
			requireNotNotFound(t, err)
			requireStatusError(t, svc, txid)
		})
	}
}

// T-0.3: one txid's fault fails the whole call; no partial answer leaks.
func TestStatusOneFaultFailsWholeCall(t *testing.T) {
	svc := tmpServices(t)
	seen, faulted := statusTestTx(t, 4).TxID().String(), statusTestTx(t, 5).TxID().String()
	evidence := newFakeEvidence()
	evidence.set(seen, arcSaid("SEEN_ON_NETWORK"), wocSaw())
	evidence.set(faulted, sourceFault(spv.BEEFSourceARC, "timed out"), wocNotFound())
	svc.setChainEvidence(evidence)
	if result, err := svc.GetStatusForTxIDs(context.Background(), []string{seen, faulted}); err == nil || result != nil {
		t.Fatalf("expected an error and no result, got %+v, %v", result, err)
	}
}

// T-0.5: a positive not-found from every source yields wdk.ErrNotFoundError
// and "unknown".
func TestStatusPositiveNotFound(t *testing.T) {
	svc := tmpServices(t)
	txid := statusTestTx(t, 6).TxID().String()
	svc.setChainEvidence(newFakeEvidence())
	if _, err := svc.MerklePath(context.Background(), txid); !errors.Is(err, wdk.ErrNotFoundError) {
		t.Fatalf("expected not-found, got %v", err)
	}
	requireStatusDetail(t, svc, txid, "unknown", nil)
}

// A tx a source sees unmined is "known" at depth 0, and positively has no
// proof yet; no proof fetch is spent on it.
func TestStatusKnownUnmined(t *testing.T) {
	svc := tmpServices(t)
	txid := statusTestTx(t, 7).TxID().String()
	evidence := newFakeEvidence()
	evidence.set(txid, arcSaid("SEEN_ON_NETWORK"), wocSaw())
	svc.setChainEvidence(evidence)
	requireStatusDetail(t, svc, txid, "known", intPtr(0))
	if _, err := svc.MerklePath(context.Background(), txid); !errors.Is(err, wdk.ErrNotFoundError) {
		t.Fatalf("expected not-found for an unmined tx, got %v", err)
	}
	if _, fetches := evidence.counts(); fetches != 0 {
		t.Fatalf("fetched a proof %d times for an unmined tx", fetches)
	}
}

// T-0.6: a fetched proof that checks is "mined" with its depth from the
// local tip, held locally or not.
func TestStatusMinedDepth(t *testing.T) {
	fx := newMinedFixture(t, false)
	addStatusHeader(t, fx.svc, &chainhash.Hash{0x02})
	addStatusHeader(t, fx.svc, &chainhash.Hash{0x03})
	evidence := newFakeEvidence()
	evidence.set(fx.txid, arcMinedAt(1), wocNotFound())
	evidence.beef[fx.txid] = fx.beef
	fx.svc.setChainEvidence(evidence)
	requireStatusDetail(t, fx.svc, fx.txid, "mined", intPtr(3))
	result, err := fx.svc.MerklePath(context.Background(), fx.txid)
	if err != nil || result.BlockHeader == nil || result.BlockHeader.Height != 1 {
		t.Fatalf("fetched proof result %+v, error %v", result, err)
	}

	storeStatusBEEF(t, fx.svc, fx.beef)
	fx.svc.setChainEvidence(nil)
	requireStatusDetail(t, fx.svc, fx.txid, "mined", intPtr(3))
}

// A mined sighting without a proof that can be fetched is only "known", and
// MerklePath is an error, not not-found.
func TestStatusMinedWithoutProofIsKnown(t *testing.T) {
	svc := tmpServices(t)
	txid := statusTestTx(t, 8).TxID().String()
	evidence := newFakeEvidence()
	evidence.set(txid, arcMinedAt(1), wocNotFound())
	evidence.fetchErr = errors.New("proof source unreachable")
	svc.setChainEvidence(evidence)
	requireStatusDetail(t, svc, txid, "known", intPtr(0))
	_, err := svc.MerklePath(context.Background(), txid)
	requireNotNotFound(t, err)
}

// T-0.7: more txids than the limit are refused before any upstream probe.
func TestStatusTxIDLimit(t *testing.T) {
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	svc.setChainEvidence(evidence)
	txids := make([]string, walletStatusTxIDLimit+1)
	for i := range txids {
		txids[i] = fmt.Sprintf("%064x", i+1)
	}
	if result, err := svc.GetStatusForTxIDs(context.Background(), txids); err == nil {
		t.Fatalf("expected the limit to refuse %d txids, got %+v", len(txids), result)
	}
	if probes, _ := evidence.counts(); probes != 0 {
		t.Fatalf("probed upstream %d times for a refused call", probes)
	}
	result, err := svc.GetStatusForTxIDs(context.Background(), txids[:walletStatusTxIDLimit])
	if err != nil || len(result.Results) != walletStatusTxIDLimit {
		t.Fatalf("a call at the limit failed: %+v, %v", result, err)
	}
}

// Every txid is validated before any probe, and the error never repeats it.
func TestStatusMalformedTxID(t *testing.T) {
	svc := tmpServices(t)
	evidence := newFakeEvidence()
	svc.setChainEvidence(evidence)
	valid := statusTestTx(t, 9).TxID().String()
	for _, txid := range []string{"abc123", strings.Repeat("zz", 32), strings.Repeat("a", 66)} {
		if _, err := svc.MerklePath(context.Background(), txid); err == nil || errors.Is(err, wdk.ErrNotFoundError) {
			t.Fatalf("MerklePath(%q) error=%v, want a malformed-txid error", txid, err)
		}
		result, err := svc.GetStatusForTxIDs(context.Background(), []string{valid, txid})
		if err == nil || result != nil || strings.Contains(err.Error(), txid) {
			t.Fatalf("GetStatusForTxIDs(valid, %q) = %+v, %v; want an error without the txid", txid, result, err)
		}
	}
	if probes, _ := evidence.counts(); probes != 0 {
		t.Fatalf("probed upstream %d times for calls with a malformed txid", probes)
	}
}

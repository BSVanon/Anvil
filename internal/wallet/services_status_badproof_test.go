package wallet

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// requireBadProofAnswer: a txid whose stored proof cannot be used answers
// "known" with no depth, alone, and the read is counted as a bad proof.
func requireBadProofAnswer(t *testing.T, svc *AnvilServices, txid string) {
	t.Helper()
	before := svc.badProofCount()
	requireStatusDetail(t, svc, txid, wdk.ResultStatusForTxIDKnown.String(), nil)
	if svc.badProofCount() <= before {
		t.Fatalf("bad proof count %d, want more than %d", svc.badProofCount(), before)
	}
}

// R8: one bad stored proof in a batch of 20 answers "known" with no depth,
// never "unknown" and never "mined", and every other txid of the batch is
// answered exactly as it would be alone. The bad proof is counted once, its
// txid is logged at debug only, and the stored proof is kept.
func TestBadStoredProofIsOneTxIDsAnswer(t *testing.T) {
	svc := tmpServices(t)
	var logs bytes.Buffer
	svc.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	evidence := newFakeEvidence()
	type want struct {
		status string
		depth  *int
	}
	var txids []string
	wants := map[string]want{}
	var bad string
	for i := 0; i < walletStatusTxIDLimit; i++ {
		sats := uint64(1000 + i)
		switch {
		case i == 9: // the bad stored proof: a root this node's header does not carry
			fx := provenFixture(t, svc, sats, svc.headerStore.Tip()+1)
			storeStatusBEEF(t, svc, fx.beef)
			forged := fx.tx.TxID()
			forged[0] ^= 0xff
			addStatusHeader(t, svc, forged)
			bad = fx.txid
			evidence.set(fx.txid, arcSaid("SEEN_ON_NETWORK"), wocSaw()) // never asked
			txids = append(txids, fx.txid)
		case i%3 == 0: // mined, from a stored proof that checks
			fx := provenFixture(t, svc, sats, svc.headerStore.Tip()+1)
			storeStatusBEEF(t, svc, fx.beef)
			root, err := fx.path.ComputeRoot(fx.tx.TxID())
			if err != nil {
				t.Fatal(err)
			}
			addStatusHeader(t, svc, root)
			txids = append(txids, fx.txid)
			wants[fx.txid] = want{status: wdk.ResultStatusForTxIDMined.String(), depth: intPtr(0)}
		case i%3 == 1: // seen upstream
			txid := statusTestTx(t, sats).TxID().String()
			evidence.set(txid, arcSaid("SEEN_ON_NETWORK"), wocSaw())
			txids = append(txids, txid)
			wants[txid] = want{status: wdk.ResultStatusForTxIDKnown.String(), depth: intPtr(0)}
		default: // positively unknown to every source
			txid := statusTestTx(t, sats).TxID().String()
			txids = append(txids, txid)
			wants[txid] = want{status: wdk.ResultStatusForTxIDNotFound.String()}
		}
	}
	svc.setChainEvidence(evidence)
	before := svc.badProofCount()
	result, err := svc.GetStatusForTxIDs(context.Background(), txids)
	if err != nil {
		t.Fatalf("one bad stored proof failed the whole batch: %v", err)
	}
	if len(result.Results) != walletStatusTxIDLimit {
		t.Fatalf("%d answers, want %d", len(result.Results), walletStatusTxIDLimit)
	}
	for i, detail := range result.Results {
		if detail.TxID != txids[i] {
			t.Fatalf("answer %d is for %s, want %s", i, detail.TxID, txids[i])
		}
		if detail.TxID == bad {
			if detail.Status != wdk.ResultStatusForTxIDKnown.String() || detail.Depth != nil {
				t.Fatalf("bad stored proof answered %+v, want known with no depth", detail)
			}
			continue
		}
		w := wants[detail.TxID]
		if detail.Status != w.status {
			t.Fatalf("answer %d: %+v, want %s", i, detail, w.status)
		}
		if w.status == wdk.ResultStatusForTxIDMined.String() {
			if detail.Depth == nil || *detail.Depth < 1 {
				t.Fatalf("mined answer %d without a depth: %+v", i, detail)
			}
			continue
		}
		if (w.depth == nil) != (detail.Depth == nil) || (w.depth != nil && *w.depth != *detail.Depth) {
			t.Fatalf("answer %d depth %v, want %v", i, detail.Depth, w.depth)
		}
	}
	if got := svc.badProofCount() - before; got != 1 {
		t.Fatalf("bad proof count grew by %d, want 1", got)
	}
	if probes, fetches := evidence.counts(); probes != 13 || fetches != 0 {
		t.Fatalf("probed %d and fetched %d times, want 13 probes (seen and unknown only) and no fetch", probes, fetches)
	}
	if strings.Contains(logs.String(), bad) {
		t.Fatalf("the bad proof's txid was logged above debug: %s", logs.String())
	}
	if _, err := svc.proofStore.GetBEEF(bad); err != nil {
		t.Fatalf("the bad stored proof was removed: %v", err)
	}
	// Alone, it answers the same, and every read is counted.
	requireBadProofAnswer(t, svc, bad)
}

// R8: the bad proof's txid is logged at debug, and only there.
func TestBadStoredProofLogsTxIDAtDebugOnly(t *testing.T) {
	fx := newMinedFixture(t, true)
	storeStatusBEEF(t, fx.svc, fx.beef)
	var logs bytes.Buffer
	fx.svc.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	requireBadProofAnswer(t, fx.svc, fx.txid)
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(line, fx.txid) && !strings.Contains(line, "level=DEBUG") {
			t.Fatalf("txid logged above debug: %s", line)
		}
	}
	if !strings.Contains(logs.String(), fx.txid) {
		t.Fatal("the bad proof's txid is not logged at debug")
	}
}

package wallet

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestReorgPassBadStoredProofIsAnError: in a reorg pass only a stored proof
// whose root is not the local header root (the orphaned block's) counts as
// none. Any other unusable stored proof, here one whose path does not prove
// the txid, is an error counted bad_proof: T is not failed, even on a
// conflict at the conflict depth.
func TestReorgPassBadStoredProofIsAnError(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	h.r.reorgStore = harnessReorgStore{h.store}
	h.cycle()
	coin := randomOutpoint(920)
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)
	T := h.spendTx(coin)
	txid := T.TxID().String()
	yes, duplicate := true, true
	other := statusTestTx(t, 921)
	path := transaction.NewMerklePath(1, [][]*transaction.PathElement{{
		{Offset: 0, Hash: other.TxID(), Txid: &yes}, {Offset: 1, Duplicate: &duplicate},
	}})
	beef, err := buildBEEFFromTx(T, hex.EncodeToString(path.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	storeStatusBEEF(t, h.svc, beef)
	if _, err := h.svc.storedPath(t.Context(), T.TxID(), txid); !errors.Is(err, errProofRefused) || errors.Is(err, errRootNotLocal) {
		t.Fatalf("the stored proof is not a bad proof of another kind: %v", err)
	}
	h.addReorged(T.Bytes(), txid, wdk.TxStatusCompleted)
	h.ev.set(txid, arcNotFound(), wocNotFound())
	h.r.reorgNext = time.Time{}
	before := h.svc.badProofCount()

	out := h.cycle()
	if out.counts.ReorgExamined != 1 || out.counts.Errors != 1 || out.counts.BadProof < 1 || out.counts.FailedConflict != 0 {
		t.Fatalf("counts %+v", out.counts)
	}
	if h.svc.badProofCount() == before {
		t.Fatal("the cycle counted no bad stored proof")
	}
	if h.store.status(txid) != wdk.TxStatusCompleted || len(h.store.events) != 0 {
		t.Fatalf("T changed on a bad stored proof: %s, %d events", h.store.status(txid), len(h.store.events))
	}
}

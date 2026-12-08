package wallet

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type outputClaim struct {
	Vout      uint32
	Spent     bool
	SpentBy   uint
	Spendable bool
	UTXORows  int
}

// spendSnapshot is what a double-spend verdict could change: the funding
// outputs the send claimed, and the outputs and change the send created.
type spendSnapshot struct {
	Funding []outputClaim
	Created []outputClaim
	Change  []wdk.UTXOStatus
}

func outputClaims(t *testing.T, nw *NodeWallet, txid string) []outputClaim {
	t.Helper()
	provider := nw.storage.(*storage.Provider)
	outputs, err := provider.OutputsEntity().Read().TxID().Equals(txid).Find(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(outputs) == 0 {
		t.Fatalf("no outputs stored for %s", txid)
	}
	claims := make([]outputClaim, 0, len(outputs))
	for _, output := range outputs {
		utxos, err := provider.UserUTXOEntity().Read().OutputID().Equals(output.ID).Find(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		claim := outputClaim{Vout: output.Vout, Spendable: output.Spendable, UTXORows: len(utxos)}
		if output.SpentBy != nil {
			claim.Spent, claim.SpentBy = true, *output.SpentBy
		}
		claims = append(claims, claim)
	}
	return claims
}

func takeSpendSnapshot(t *testing.T, nw *NodeWallet, fundingTxID, txid string) spendSnapshot {
	t.Helper()
	return spendSnapshot{
		Funding: outputClaims(t, nw, fundingTxID),
		Created: outputClaims(t, nw, txid),
		Change:  changeUTXOStatuses(t, nw, txid),
	}
}

// sentStorageTx funds a real storage wallet and sends from it; the
// broadcaster accepts the send, so it is unproven with its input claimed.
func sentStorageTx(t *testing.T) (nw *NodeWallet, fundingTxID, txid string) {
	t.Helper()
	nw, state := newStorageBroadcastWallet(t)
	fundingTxID = fundStorageWallet(t, nw)
	state.Store(storageAnswerAccepted)
	txid = sendFromStorageWallet(t, nw)
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusUnproven {
		t.Fatalf("accepted transaction status=%s, want unproven", got)
	}
	return nw, fundingTxID, txid
}

// applyDoubleSpendReport feeds the toolbox a double-spend report with a
// competing transaction, the strongest rejection an event can carry. The
// toolbox re-checks the network through GetStatusForTxIDs before it acts.
func applyDoubleSpendReport(t *testing.T, nw *NodeWallet, txid string) {
	t.Helper()
	competing := strings.Repeat("ab", 32)
	if _, err := nw.storage.(*storage.Provider).ProcessExternalTxStatusUpdate(context.Background(), wdk.BroadcastStatusEvent{
		TxID: txid, Status: "DOUBLE_SPEND_ATTEMPTED", CompetingTxs: []string{competing},
	}); err != nil {
		t.Fatal(err)
	}
}

// T-0.4: when every probe source positively does not know the tx, a
// double-spend report fails it, and FailKnownTxAsDoubleSpend leaves the
// spent input claimed: nothing is restored to spendable, and the created
// outputs and change are untouched.
func TestPositiveNotFoundDoubleSpendKeepsInputsClaimed(t *testing.T) {
	nw, fundingTxID, txid := sentStorageTx(t)
	before := takeSpendSnapshot(t, nw, fundingTxID, txid)
	for _, claim := range before.Funding {
		if !claim.Spent || claim.Spendable {
			t.Fatalf("the send did not claim its funding output: %+v", before.Funding)
		}
	}

	evidence := newFakeEvidence() // every txid is positively not found
	nw.services.setChainEvidence(evidence)
	applyDoubleSpendReport(t, nw, txid)

	if probes, _ := evidence.counts(); probes == 0 {
		t.Fatal("the toolbox never re-checked the network through the wallet services")
	}
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusFailed {
		t.Fatalf("transaction status=%s, want failed", got)
	}
	if after := takeSpendSnapshot(t, nw, fundingTxID, txid); !reflect.DeepEqual(before, after) {
		t.Fatalf("a double-spend failure changed claimed outputs:\nbefore %+v\nafter  %+v", before, after)
	}
}

// I1: when a probe source sees the tx, the same report does not fail it.
func TestSeenTxBlocksDoubleSpendFailure(t *testing.T) {
	nw, fundingTxID, txid := sentStorageTx(t)
	before := takeSpendSnapshot(t, nw, fundingTxID, txid)

	evidence := newFakeEvidence()
	evidence.status[txid] = &spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK", Source: spv.BEEFSourceARC}
	nw.services.setChainEvidence(evidence)
	applyDoubleSpendReport(t, nw, txid)

	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusUnproven {
		t.Fatalf("transaction status=%s, want unproven", got)
	}
	if after := takeSpendSnapshot(t, nw, fundingTxID, txid); !reflect.DeepEqual(before, after) {
		t.Fatalf("a refuted double-spend report changed outputs:\nbefore %+v\nafter  %+v", before, after)
	}
}

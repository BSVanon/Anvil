package wallet

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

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
	evidence.set(txid, arcSaid("SEEN_ON_NETWORK"), wocNotFound())
	nw.services.setChainEvidence(evidence)
	applyDoubleSpendReport(t, nw, txid)

	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusUnproven {
		t.Fatalf("transaction status=%s, want unproven", got)
	}
	if after := takeSpendSnapshot(t, nw, fundingTxID, txid); !reflect.DeepEqual(before, after) {
		t.Fatalf("a refuted double-spend report changed outputs:\nbefore %+v\nafter  %+v", before, after)
	}
}

// sendingStorageTx sends from a funded storage wallet while the broadcaster
// answers only STORED, so the send stays sending with its input claimed.
func sendingStorageTx(t *testing.T) (nw *NodeWallet, fundingTxID, txid string) {
	t.Helper()
	nw, state := newStorageBroadcastWallet(t)
	fundingTxID = fundStorageWallet(t, nw)
	state.Store(storageAnswerAmbiguous)
	txid = sendFromStorageWallet(t, nw)
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusSending {
		t.Fatalf("ambiguous transaction status=%s, want sending", got)
	}
	return nw, fundingTxID, txid
}

// requireNotPromoted checks a double-spend report did not promote the tx:
// it is not unproven, and no output claim, spendable flag or utxo row
// changed, so its inputs stay claimed and no output became spendable.
func requireNotPromoted(t *testing.T, nw *NodeWallet, txid string, before, after spendSnapshot) {
	t.Helper()
	if got := storageTransactionStatus(t, nw, txid); got == wdk.TxStatusUnproven || got == wdk.TxStatusCompleted {
		t.Fatalf("transaction status=%s: a REJECTED record promoted it", got)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("a double-spend report changed outputs:\nbefore %+v\nafter  %+v", before, after)
	}
}

// B1: an ARC REJECTED record is not a sighting. With WhatsOnChain not
// knowing the tx either, the services answer "unknown", never "known", so the
// toolbox's double-spend re-check cannot promote a sending tx.
func TestRejectedRecordDoesNotPromoteSendingTx(t *testing.T) {
	nw, fundingTxID, txid := sendingStorageTx(t)
	before := takeSpendSnapshot(t, nw, fundingTxID, txid)

	evidence := newFakeEvidence()
	evidence.set(txid, arcSaid("REJECTED"), wocNotFound())
	nw.services.setChainEvidence(evidence)
	applyDoubleSpendReport(t, nw, txid)

	if probes, _ := evidence.counts(); probes == 0 {
		t.Fatal("the toolbox never re-checked the network through the wallet services")
	}
	requireNotPromoted(t, nw, txid, before, takeSpendSnapshot(t, nw, fundingTxID, txid))
}

// B1: the same holds for a tx the network lost, the wallet requeued, and the
// node's broadcaster accepted again (KnownTx unmined, tx sending): a REJECTED
// record must not promote its change.
func TestRejectedRecordDoesNotPromoteRequeuedTx(t *testing.T) {
	nw, fundingTxID, txid := sentStorageTx(t)
	provider := nw.storage.(*storage.Provider)
	evidence := newFakeEvidence()
	evidence.set(txid, arcSaid("REJECTED"), wocNotFound())
	nw.services.setChainEvidence(evidence)

	ctx := context.Background()
	if _, err := provider.ProcessExternalTxStatusUpdate(ctx, wdk.BroadcastStatusEvent{TxID: txid, Status: "REJECTED"}); err != nil {
		t.Fatal(err)
	}
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusSending {
		t.Fatalf("requeued transaction status=%s, want sending", got)
	}
	if _, err := provider.SendWaitingTransactions(ctx, -time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusSending {
		t.Fatalf("rebroadcast transaction status=%s, want sending", got)
	}
	requireChangeStatus(t, nw, txid, wdk.UTXOStatusSending)
	before := takeSpendSnapshot(t, nw, fundingTxID, txid)

	applyDoubleSpendReport(t, nw, txid)

	requireNotPromoted(t, nw, txid, before, takeSpendSnapshot(t, nw, fundingTxID, txid))
	requireChangeStatus(t, nw, txid, wdk.UTXOStatusSending)
}

// statusVerdicts is a StatusOverride holding fixed verdicts.
type statusVerdicts map[string]wdk.TxStatusDetail

func (v statusVerdicts) StatusFor(txid string) (wdk.TxStatusDetail, bool) {
	detail, ok := v[txid]
	return detail, ok
}

// The repair's "unknown" verdict answers before any probe: a double-spend
// report then fails a sending tx whose ARC record says
// DOUBLE_SPEND_ATTEMPTED, though WhatsOnChain would have sighted it, and
// FailKnownTxAsDoubleSpend keeps its input claimed.
func TestOverrideUnknownFailsDoubleSpendAttemptedTx(t *testing.T) {
	nw, fundingTxID, txid := sendingStorageTx(t)
	before := takeSpendSnapshot(t, nw, fundingTxID, txid)

	evidence := newFakeEvidence()
	evidence.set(txid, arcSaid("DOUBLE_SPEND_ATTEMPTED"), wocSaw())
	nw.services.setChainEvidence(evidence)
	nw.SetStatusOverride(statusVerdicts{txid: {Status: wdk.ResultStatusForTxIDNotFound.String()}})
	applyDoubleSpendReport(t, nw, txid)

	if probes, _ := evidence.counts(); probes != 0 {
		t.Fatalf("probed upstream %d times past the override", probes)
	}
	if got := storageTransactionStatus(t, nw, txid); got != wdk.TxStatusFailed {
		t.Fatalf("transaction status=%s, want failed", got)
	}
	after := takeSpendSnapshot(t, nw, fundingTxID, txid)
	for _, claim := range after.Funding {
		if !claim.Spent || claim.Spendable {
			t.Fatalf("the failed send released its input: %+v", after.Funding)
		}
	}
	if !reflect.DeepEqual(before.Funding, after.Funding) {
		t.Fatalf("the failure changed the funding claims:\nbefore %+v\nafter  %+v", before.Funding, after.Funding)
	}
}

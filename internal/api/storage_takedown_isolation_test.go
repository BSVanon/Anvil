package api

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// toolboxActionIsUnsigned reports whether the toolbox still holds the action
// of that reference unsigned.
func toolboxActionIsUnsigned(t *testing.T, tb *storageToolbox, reference string) bool {
	t.Helper()
	rows, err := tb.provider.TransactionEntity().Read().Reference().Equals(reference).Find(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatalf("action row = %+v error=%v", rows, err)
	}
	return rows[0].Status == wdk.TxStatusUnsigned
}

// unsignedRevocationReference returns the reference of the one unsigned
// revocation action the toolbox holds for obj.
func unsignedRevocationReference(t *testing.T, tb *storageToolbox, obj filestorage.Object) string {
	t.Helper()
	rows, err := tb.provider.TransactionEntity().Read().Status().Equals(wdk.TxStatusUnsigned).Labels().ContainAll(
		"uhrp revocation", "object_identifier_"+hex.EncodeToString([]byte(obj.ID))).Find(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatalf("unsigned revocation rows = %d error=%v, want 1", len(rows), err)
	}
	return rows[0].Reference
}

// Recovery of one object's takedown aborts only that object's unsigned
// revocation, and only once it is older than five minutes. It leaves another
// object's old unsigned revocation, an operator's unlabelled old unsigned
// action, and (first pass) the object's own young revocation. The toolbox is
// real, so the label and age filtering is the node wallet's own code.
func TestStorageTakedownRecoveryAbortsOnlyThisObjectsOldRevocation(t *testing.T) {
	tb := newStorageToolbox(t, 24*3600)
	storeA, objA, submitsA := advertiseThenStopTakedown(t, tb, filestorage.TakedownBeforeReferenceKept)
	_, objB, _ := advertiseThenStopTakedown(t, tb, filestorage.TakedownBeforeReferenceKept)
	refA := unsignedRevocationReference(t, tb, objA)
	refB := unsignedRevocationReference(t, tb, objB)
	refOperator := createOperatorUnsignedAction(t, tb)

	restarted := reopenStorage(t, storeA)
	aborting := filestorage.NewAdvertiser(&nodeAbortToolboxWallet{Wallet: tb.node, provider: tb.provider}, "https://storage.invalid", submitsA.submit)

	// Every action is younger than five minutes: nothing is aborted.
	if _, err := restarted.RetryAdvertisements(t.Context(), aborting); !errors.Is(err, filestorage.ErrRevocationAwaitingSweep) {
		t.Fatalf("recovery of a young revocation = %v, want ErrRevocationAwaitingSweep", err)
	}
	for name, ref := range map[string]string{"A's young revocation": refA, "B's revocation": refB, "the operator's action": refOperator} {
		if !toolboxActionIsUnsigned(t, tb, ref) {
			t.Fatalf("%s was aborted while younger than five minutes", name)
		}
	}

	// Every action is now older than five minutes: only A's is aborted.
	tb.backdateUnsigned(t, 10*time.Minute)
	if _, err := restarted.RetryAdvertisements(t.Context(), aborting); err != nil {
		t.Fatalf("recovery of A: %v", err)
	}
	if toolboxActionIsUnsigned(t, tb, refA) {
		t.Fatal("A's old unsigned revocation was not aborted")
	}
	if !toolboxActionIsUnsigned(t, tb, refB) {
		t.Fatal("recovery of A aborted B's old unsigned revocation")
	}
	if !toolboxActionIsUnsigned(t, tb, refOperator) {
		t.Fatal("recovery of A aborted the operator's old unsigned action")
	}
	for _, action := range toolboxRevocationActions(t, tb.node, objA) {
		if action.Status == wallet.ActionStatusUnsigned || action.Status == wallet.ActionStatusNoSend {
			t.Fatalf("toolbox still holds an unfinished revocation of A: %+v", action)
		}
	}
	if got := submitsA.revocations(t, objA.AdvertOutpoint); got != 1 {
		t.Fatalf("revocations of A submitted = %d, want 1", got)
	}
}

// createOperatorUnsignedAction leaves an unlabelled unsigned action in the
// toolbox, as an operator's own wallet action would, and returns its reference.
func createOperatorUnsignedAction(t *testing.T, tb *storageToolbox) string {
	t.Helper()
	lock := append(append([]byte{0x76, 0xa9, 0x14}, make([]byte, 20)...), 0x88, 0xac)
	noSign, noDelay, noRandom := false, false, false
	created, err := tb.node.CreateAction(t.Context(), wallet.CreateActionArgs{
		Description: "operator action",
		Outputs:     []wallet.CreateActionOutput{{LockingScript: lock, Satoshis: 1000, OutputDescription: "operator output"}},
		Options:     &wallet.CreateActionOptions{SignAndProcess: &noSign, AcceptDelayedBroadcast: &noDelay, RandomizeOutputs: &noRandom},
	}, "")
	if err != nil || created == nil || created.SignableTransaction == nil {
		t.Fatalf("operator action = %+v error=%v", created, err)
	}
	return string(created.SignableTransaction.Reference)
}

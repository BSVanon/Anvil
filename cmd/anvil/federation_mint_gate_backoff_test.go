package main

import (
	"errors"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/wallet"
)

func TestMintGateCompletedWalletMintDoesNotClearSubmitFailureBackoff(t *testing.T) {
	f := newMintFixture(t, "")
	if err := f.gate.Allow(); err != nil {
		t.Fatal(err)
	}
	txid := f.mint(1)
	f.gate.RecordSubmitFailure(txid)
	next := f.gate.st.NextAllowed
	f.verdicts[txid] = wallet.TxVerdictCompleted

	if err := f.gate.Allow(); !errors.Is(err, errMintGated) {
		t.Fatalf("completed wallet mint with absent advert passed its submit-failure backoff: %v", err)
	}
	if f.gate.st.Streak != 1 || !f.gate.st.NextAllowed.Equal(next) {
		t.Fatalf("completed wallet mint cleared submit-failure state: %+v", f.gate.st)
	}
}

func TestMintGateSubmitFailureBackoffDoublesToCapDespiteWalletCompletion(t *testing.T) {
	f := newMintFixture(t, "")
	waits := []time.Duration{
		mintTestInterval, 2 * mintTestInterval, 4 * mintTestInterval,
		8 * mintTestInterval, 16 * mintTestInterval, 32 * mintTestInterval, 24 * time.Hour, 24 * time.Hour,
	}
	for i, wait := range waits {
		if err := f.gate.Allow(); err != nil {
			t.Fatalf("failure %d did not open at its deadline: %v", i+1, err)
		}
		txid := f.mint(uint64(i + 1))
		failedAt := f.clock
		f.gate.RecordSubmitFailure(txid)
		f.verdicts[txid] = wallet.TxVerdictCompleted
		if err := f.gate.Allow(); !errors.Is(err, errMintGated) {
			t.Fatalf("failure %d passed after wallet completion: %v", i+1, err)
		}
		wantNext := failedAt.Add(wait)
		if f.gate.st.Streak != i+1 || !f.gate.st.NextAllowed.Equal(wantNext) {
			t.Fatalf("failure %d state=%+v, want streak=%d next=%v", i+1, f.gate.st, i+1, wantNext)
		}
		f.clock = wantNext
	}

	lastTxID := f.gate.st.Mints[0].TxID
	f.gate.RecordSubmitSuccess(lastTxID)
	if f.gate.st.Streak != 0 || !f.gate.st.NextAllowed.IsZero() {
		t.Fatalf("stored advertisement did not clear capped backoff: %+v", f.gate.st)
	}
}

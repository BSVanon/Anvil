package topics

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// A transaction with very many outputs costs a signature verification for each
// one the topic admits. The submit's deadline reaches that loop through the
// adapter: a deadline that passes part-way ends admission with the context's
// error (the submit route answers 504) instead of running every output.
func TestAdapterAdmissionStopsAtTheSubmitDeadline(t *testing.T) {
	const outputs = 1500
	locking := script.NewFromBytes(uhrpGoldenScriptBytes(t))
	tx := transaction.NewTransaction()
	for range outputs {
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: locking, Satoshis: 1})
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	adapter := NewAdapter(UHRPTopicName, NewUHRPTopicManager(), &overlay.MetaData{Name: "UHRP"})

	// Without a deadline every output is verified and admitted.
	started := time.Now()
	full, err := adapter.IdentifyAdmissibleOutputs(context.Background(), beef, tx.TxID(), nil)
	if err != nil || len(full.OutputsToAdmit) != outputs {
		t.Fatalf("no deadline: admitted=%d err=%v", len(full.OutputsToAdmit), err)
	}
	fullTime := time.Since(started)

	ctx, cancel := context.WithTimeout(context.Background(), fullTime/10)
	defer cancel()
	started = time.Now()
	partial, err := adapter.IdentifyAdmissibleOutputs(ctx, beef, tx.TxID(), nil)
	elapsed := time.Since(started)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admission past the deadline returned admitted=%d err=%v after %v (full run %v), want the context's deadline error",
			len(partial.OutputsToAdmit), err, elapsed, fullTime)
	}
	if elapsed > fullTime/2 {
		t.Fatalf("admission took %v after its deadline of %v (full run %v)", elapsed, fullTime/10, fullTime)
	}
}

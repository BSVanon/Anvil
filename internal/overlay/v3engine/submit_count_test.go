package v3engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
)

// admitsNothingManager is a topic manager whose STEAK admits no output.
type admitsNothingManager struct{ countingManager }

func (admitsNothingManager) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	return overlay.AdmittanceInstructions{}, nil
}

func submitsNow() uint64 {
	return counters.Default.Operator().Families[counters.OverlaySubmits].Total
}

// A submit counts when its STEAK admits at least one output, the first
// time: an empty admit counts 0, a first admit counts 1, and a resubmit of
// the same transaction counts 0 (the engine answers a known transaction with
// empty instructions).
func TestSubmitCountsOnlyAFirstAdmission(t *testing.T) {
	eng, _ := newTestEngine(t)
	var calls atomic.Int32
	eng.RegisterTopicManager("tm_count_none", admitsNothingManager{countingManager{calls: &calls, name: "tm_count_none"}})
	eng.RegisterTopicManager("tm_count_one", countingManager{calls: &calls, name: "tm_count_one"})
	mux := http.NewServeMux()
	NewHandlers(eng).Register(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	lock := &script.Script{}
	_ = lock.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: lock, Satoshis: 0})
	beef := encodeFixtureBEEF(t, tx, true)

	submit := func(topic string) uint64 {
		t.Helper()
		before := submitsNow()
		if status, raw := postSubmitWithTopics(t, srv.URL, beef, `["`+topic+`"]`); status != http.StatusOK {
			t.Fatalf("submit %s = %d %s", topic, status, raw)
		}
		return submitsNow() - before
	}
	if got := submit("tm_count_none"); got != 0 {
		t.Fatalf("a STEAK admitting nothing counted %d", got)
	}
	if got := submit("tm_count_one"); got != 1 {
		t.Fatalf("a first admission counted %d, want 1", got)
	}
	if got := submit("tm_count_one"); got != 0 {
		t.Fatalf("a resubmit counted %d, want 0", got)
	}
}

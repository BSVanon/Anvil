package wallet

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

// markEvidence records whether each status probe carried the cool-down
// wait mark.
type markEvidence struct {
	*fakeEvidence
	marked, unmarked atomic.Int32
}

func (e *markEvidence) ProbeTxSources(ctx context.Context, txid string) []spv.TxSourceAnswer {
	if spv.CooldownWaitAllowed(ctx) {
		e.marked.Add(1)
	} else {
		e.unmarked.Add(1)
	}
	return e.fakeEvidence.ProbeTxSources(ctx, txid)
}

// The repair's probe may wait out a short WhatsOnChain cool-down (v3.9.4
// S1); the wallet library's own status calls keep the immediate fault.
func TestReconcileProbeMarksCooldownWaitLibraryCallsDoNot(t *testing.T) {
	svc := tmpServices(t)
	e := &markEvidence{fakeEvidence: newFakeEvidence()}
	svc.setChainEvidence(e)
	txid := strings.Repeat("ab", 32)
	hash, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		t.Fatal(err)
	}
	ev := newReconcileEvidence(svc, nil, newReconcileBackoff(), 6, 10, 0)
	ev.probe(context.Background(), hash, txid)
	if e.marked.Load() != 1 || e.unmarked.Load() != 0 {
		t.Fatalf("reconciler probe: marked=%d unmarked=%d, want 1/0", e.marked.Load(), e.unmarked.Load())
	}
	_, _ = svc.GetStatusForTxIDs(context.Background(), []string{txid})
	if e.unmarked.Load() == 0 || e.marked.Load() != 1 {
		t.Fatalf("library status call: marked=%d unmarked=%d, want it unmarked", e.marked.Load(), e.unmarked.Load())
	}
}

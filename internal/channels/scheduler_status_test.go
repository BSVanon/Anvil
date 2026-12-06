package channels

import (
	"testing"

	internals "github.com/BSVanon/Anvil/internal/spv"
)

// CH2-C2 (review F2): a paid request never calls the status source; the
// scheduler pass asks it once per channel per new tip, and a positive unmined
// answer deactivates the channel from the pass, never mid-request.
func TestPaidRequestsMakeNoStatusCallAndThePassMakesOnePerTip(t *testing.T) {
	f, scheduler, broadcaster, logs := scheduledFixture(t)
	f.accept(1, 100)
	f.proofs.statusCalls.Store(0)

	if _, _, err := f.service.AcceptPaidUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200), Price: 50}); err != nil {
		t.Fatalf("paid update: %v", err)
	}
	if _, err := f.service.StatusFor(f.ctx, f.channelID, f.record.PayerIdentityKey); err != nil {
		t.Fatalf("status: %v", err)
	}
	if calls := f.proofs.statusCalls.Load(); calls != 0 {
		t.Fatalf("paid request and status made %d status calls, want 0", calls)
	}

	// The status source now answers "seen, unmined" while the node's headers
	// still hold the proof: the request is served, nothing is deactivated.
	f.proofs.status = &internals.TxStatusResult{Found: true, Mined: false}
	if _, _, err := f.service.AcceptPaidUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 3, Amount: 300, Signature: f.signature(300), Price: 50}); err != nil {
		t.Fatalf("paid update with an unmined status answer: %v", err)
	}
	if record, _ := f.store.Get(f.channelID); record.State != StateActive || f.proofs.statusCalls.Load() != 0 {
		t.Fatalf("mid-request: state %s, %d status calls", record.State, f.proofs.statusCalls.Load())
	}

	// The pass makes the one call at this tip and deactivates from it.
	scheduler.Pass(f.ctx)
	record, _ := f.store.Get(f.channelID)
	if record.State != StateAwaitingConfirmation || len(record.ConfirmationBEEF) == 0 || record.LastAmount != 300 || f.proofs.statusCalls.Load() != 1 || logs.warnings.Load() != 1 {
		t.Fatalf("after the pass: state %s proof=%d amount=%d, %d status calls, %d warnings", record.State, len(record.ConfirmationBEEF), record.LastAmount, f.proofs.statusCalls.Load(), logs.warnings.Load())
	}
	scheduler.Pass(f.ctx)
	if calls := f.proofs.statusCalls.Load(); calls != 1 {
		t.Fatalf("a second pass at the same tip made another call: %d", calls)
	}

	// Sane again: the next tip re-credits from the kept proof (local), the
	// one after asks the source again; never more than one call per tip.
	f.proofs.status = &internals.TxStatusResult{Found: true, Mined: true, BlockHeight: 90}
	f.chain.height = 101
	scheduler.Pass(f.ctx)
	if record, _ := f.store.Get(f.channelID); record.State != StateActive || f.proofs.statusCalls.Load() != 1 {
		t.Fatalf("re-credit at 101: state %s, %d status calls", record.State, f.proofs.statusCalls.Load())
	}
	for _, height := range []uint32{102, 102, 103} {
		f.chain.height = height
		scheduler.Pass(f.ctx)
	}
	if calls := f.proofs.statusCalls.Load(); calls != 3 {
		t.Fatalf("passes at 102, 102, 103 made %d status calls in all, want 3 (one per new tip)", calls)
	}
	if record, _ := f.store.Get(f.channelID); record.State != StateActive || broadcaster.count() != 0 {
		t.Fatalf("after the passes: state %s, %d broadcasts", record.State, broadcaster.count())
	}
}

package channels

import (
	"context"
	"testing"
	"time"

	internals "github.com/BSVanon/Anvil/internal/spv"
)

// blockingProofs holds every TxStatus call until release is closed.
type blockingProofs struct {
	*testProofs
	entered chan struct{}
	release chan struct{}
}

func (p *blockingProofs) TxStatusContext(ctx context.Context, _ string) (*internals.TxStatusResult, error) {
	p.entered <- struct{}{}
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &internals.TxStatusResult{Found: true, Mined: false}, nil
}

// CH2-R2-1: the status call runs with no channel lock, so a paid request on
// the channel is answered while the call is outstanding, and the late answer
// does not deactivate a channel that moved on to a newer sequence.
func TestRecheckStatusCallHoldsNoChannelLock(t *testing.T) {
	f := activeChannelFixture(t)
	f.accept(1, 100)
	blocking := &blockingProofs{testProofs: f.proofs, entered: make(chan struct{}, 1), release: make(chan struct{})}
	f.service.proofs = blocking
	done := make(chan bool, 1)
	go func() {
		deactivated, _ := f.service.recheckDepositStatus(f.ctx, f.channelID)
		done <- deactivated
	}()
	<-blocking.entered
	answered := make(chan error, 1)
	go func() {
		_, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200)})
		answered <- err
	}()
	select {
	case err := <-answered:
		if err != nil {
			t.Fatalf("paid update while the status call was outstanding: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(blocking.release)
		t.Fatal("a paid request waited behind the status call")
	}
	close(blocking.release)
	if deactivated := <-done; deactivated {
		t.Fatal("a status answer read before the update deactivated the channel at a newer sequence")
	}
	if record, _ := f.store.Get(f.channelID); record.State != StateActive || record.LastSequence != 2 {
		t.Fatalf("channel after the late answer: %s seq %d", record.State, record.LastSequence)
	}
}

package channels

import (
	"context"
	"testing"
	"time"

	internals "github.com/BSVanon/Anvil/internal/spv"
)

// gatedProofs holds every TxStatus call until release is closed, then answers
// as the wrapped source does.
type gatedProofs struct {
	*testProofs
	entered chan struct{}
	release chan struct{}
}

func (p *gatedProofs) TxStatusContext(ctx context.Context, txid string) (*internals.TxStatusResult, error) {
	p.entered <- struct{}{}
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.testProofs.TxStatus(txid)
}

// awaitingWithoutProof is a channel with an accepted update that awaits its
// deposit confirmation with no kept proof, so a credit must go to the network.
func awaitingWithoutProof(t *testing.T) *channelFixture {
	t.Helper()
	f := activeChannelFixture(t)
	f.accept(1, 100)
	record, _ := f.store.Get(f.channelID)
	if err := f.service.deactivate(f.channelID, record); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Update(f.channelID, func(next *Record) error {
		next.ConfirmationBEEF = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// MF-CH2: the scheduler's revisit of an awaiting channel makes its status and
// proof calls with no channel lock, so a paid request on the channel is
// answered while the call is outstanding; the late success is applied on a
// fresh read and loses neither the request's neighbours nor the channel's
// newer fields.
func TestAwaitingRevisitHoldsNoChannelLockAcrossTheNetworkCall(t *testing.T) {
	f := awaitingWithoutProof(t)
	gated := &gatedProofs{testProofs: f.proofs, entered: make(chan struct{}, 1), release: make(chan struct{})}
	f.service.proofs = gated
	scheduler := NewScheduler(f.service, &fakeBroadcaster{}, SchedulerOptions{})
	done := make(chan error, 1)
	go func() {
		entry, _ := f.store.admissionEntry(f.channelID)
		scheduler.revisit(f.ctx, entry, 140)
		done <- nil
	}()
	<-gated.entered
	answered := make(chan error, 1)
	go func() {
		_, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200)})
		answered <- err
	}()
	select {
	case err := <-answered:
		if ErrorCode(err) != CodeNotCredited {
			t.Fatalf("paid request on the awaiting channel = %v, want %s", err, CodeNotCredited)
		}
	case <-time.After(2 * time.Second):
		close(gated.release)
		t.Fatal("a paid request waited behind the credit's network call")
	}
	// A newer field written while the call is outstanding must survive the late credit.
	if _, err := f.store.Update(f.channelID, func(next *Record) error {
		next.OpenedAt = 12345
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	close(gated.release)
	if err := <-done; err != nil {
		t.Fatalf("credit after the call returned: %v", err)
	}
	record, _ := f.store.Get(f.channelID)
	if record.State != StateActive || len(record.ConfirmationBEEF) == 0 || record.OpenedAt != 12345 {
		t.Fatalf("after the late credit: state %s, proof %d bytes, openedAt %d", record.State, len(record.ConfirmationBEEF), record.OpenedAt)
	}
}

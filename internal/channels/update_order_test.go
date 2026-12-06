package channels

import (
	"errors"
	"testing"
)

// The paid-route checks run in the draft's §6.4 order (CH2-A): credit and
// state, then stale, exceeds-deposit, insufficient-payment, signature.
func TestAcceptUpdateChecksRunInDraftOrder(t *testing.T) {
	fixture := activeChannelFixture(t)
	accept := func(seq, amount, price uint64, signature string) error {
		_, err := fixture.service.AcceptUpdate(fixture.ctx, Update{ChannelID: fixture.channelID, Sequence: seq, Amount: amount, Signature: signature, Price: price})
		return err
	}
	if err := accept(1, 100, 100, fixture.signature(100)); err != nil {
		t.Fatalf("first update: %v", err)
	}
	setState := func(state string) {
		if _, err := fixture.store.Update(fixture.channelID, func(next *Record) error { next.State = state; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	setState(StateClosing)
	if err := accept(1, 100, 100, fixture.signature(100)); ErrorCode(err) != CodeClosed {
		t.Fatalf("closing channel = %v, want %s before stale", err, CodeClosed)
	}
	setState(StateActive)

	err := accept(1, 20_000, 100, fixture.signature(100))
	var stale *StaleError
	if ErrorCode(err) != CodeStale || !errors.As(err, &stale) || stale.Seq != 1 || stale.Amount != 100 {
		t.Fatalf("stale and exceeding = %v (stale %+v), want %s with the node's seq and amount", err, stale, CodeStale)
	}
	if err := accept(2, 20_000, 1_000_000, "00"); ErrorCode(err) != CodeExceedsDeposit {
		t.Fatalf("exceeding and short = %v, want %s before %s", err, CodeExceedsDeposit, CodeInsufficientPayment)
	}
	if err := accept(2, 150, 100, "00"); ErrorCode(err) != CodeInsufficientPayment {
		t.Fatalf("short with a bad signature = %v, want %s before %s", err, CodeInsufficientPayment, CodeBadSignature)
	}
	if err := accept(2, 200, 100, "00"); ErrorCode(err) != CodeBadSignature {
		t.Fatalf("exact debit with a bad signature = %v, want %s", err, CodeBadSignature)
	}
	// A zero price (a free route) skips the insufficient-payment check.
	if err := accept(2, 101, 0, fixture.signature(101)); err != nil {
		t.Fatalf("price 0 update: %v", err)
	}
	record, _ := fixture.store.Get(fixture.channelID)
	if record.LastSequence != 2 || record.LastAmount != 101 {
		t.Fatalf("record = seq %d amount %d", record.LastSequence, record.LastAmount)
	}
}

package gossip

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

// The refund helper allows at most burst refunds per window and restarts the
// window a minute after its first refund.
func TestRefundWindowCapsAndResets(t *testing.T) {
	var w refundWindow
	t0 := time.Unix(1_000_000, 0)
	for i := 0; i < 5; i++ {
		if !w.allow(t0.Add(time.Duration(i)*time.Second), 5) {
			t.Fatalf("refund %d denied inside the cap", i)
		}
	}
	if w.allow(t0.Add(30*time.Second), 5) {
		t.Fatal("a refund past the cap was allowed")
	}
	if w.allow(t0.Add(59*time.Second), 5) {
		t.Fatal("window restarted before a minute")
	}
	if !w.allow(t0.Add(time.Minute), 5) {
		t.Fatal("window did not reset after a minute")
	}
	if w.refunds != 1 {
		t.Fatalf("refunds after reset = %d, want 1", w.refunds)
	}
}

// A non-class peer resending one signed envelope into a faulting store gets
// exactly burst refunds; after that the charge stands, the bucket drains, and
// further sends are rate-dropped.
func TestStoreFaultRefundsAreCappedForNonClassPeer(t *testing.T) {
	f := newFutureDropFixture(t)
	f.m.ratePerSec = 0.000001 // no refill during the test
	burst := f.m.rateBurst
	raw, _ := json.Marshal(f.signed("app:refundcap", "p", time.Now().Unix()))
	f.store.Close()

	total := 2*burst + 10
	faults, drops := 0, 0
	for i := 0; i < total; i++ {
		d, err := f.m.onDataAfterClassRate(f.sender, raw, true)
		if err != nil {
			t.Fatal(err)
		}
		switch d {
		case dataStoreFault:
			faults++
		case dataRejected:
			drops++
		default:
			t.Fatalf("send %d = %v", i, d)
		}
	}
	if faults != 2*burst || drops != 10 {
		t.Fatalf("faults=%d drops=%d, want %d and 10", faults, drops, 2*burst)
	}
	f.m.peerRateMu.Lock()
	pr := f.m.peerRates[f.sender]
	refunds, tokens := pr.refunds, pr.tokens
	f.m.peerRateMu.Unlock()
	if refunds != burst {
		t.Fatalf("refunds = %d, want exactly %d", refunds, burst)
	}
	if tokens >= 1 {
		t.Fatalf("bucket did not drain: tokens = %v", tokens)
	}
	if _, d, _, _ := peerBucket(f.m, f.sender); d != 10 {
		t.Fatalf("dropCount = %d, want 10", d)
	}
}

// Past a minute the non-class refund window starts again.
func TestNonClassRefundWindowResetsAfterAMinute(t *testing.T) {
	f := newFutureDropFixture(t)
	burst := f.m.rateBurst
	f.m.allowPeerMessage(f.sender)
	for i := 0; i < burst+3; i++ {
		f.m.refundPeerMessage(f.sender)
	}
	f.m.peerRateMu.Lock()
	pr := f.m.peerRates[f.sender]
	if pr.refunds != burst {
		t.Fatalf("refunds = %d, want %d", pr.refunds, burst)
	}
	pr.refundStart = pr.refundStart.Add(-2 * time.Minute)
	pr.tokens = 0
	f.m.peerRateMu.Unlock()
	f.m.refundPeerMessage(f.sender)
	if tokens, _, _, _ := peerBucket(f.m, f.sender); math.Abs(tokens-1) > 0.01 {
		t.Fatalf("refund after the window reset: tokens = %v, want 1", tokens)
	}
}

// The same cap holds for a class peer's frames.
func TestStoreFaultRefundsAreCappedForClassPeer(t *testing.T) {
	c := newClassFaultFixture(t)
	const burst = 100 // newClassFaultFixture's class burst
	raw := c.raw("same")
	c.store.Close()
	extra := 10
	for i := 0; i < 2*burst+extra; i++ {
		if err := c.m.onData(c.id, raw); err != nil {
			t.Fatal(err)
		}
	}
	c.m.classes.mu.Lock()
	rate := c.m.classes.rates[c.id]
	refunds, tokens := rate.refunds, rate.tokens
	c.m.classes.mu.Unlock()
	if refunds != burst {
		t.Fatalf("class refunds = %d, want exactly %d", refunds, burst)
	}
	if tokens >= 1 {
		t.Fatalf("class bucket did not drain: tokens = %v", tokens)
	}
	class, _ := c.m.classes.classFor(c.id)
	if got := class.throttled.Load(); got != int64(extra) {
		t.Fatalf("throttled = %d, want %d", got, extra)
	}
}

// The class refund window restarts after a minute.
func TestClassRefundWindowResetsAfterAMinute(t *testing.T) {
	c := newClassFaultFixture(t)
	if !c.m.classes.takeFrame(c.id) {
		t.Fatal("first frame refused")
	}
	for i := 0; i < 105; i++ {
		c.m.classes.refundFrame(c.id)
	}
	c.m.classes.mu.Lock()
	rate := c.m.classes.rates[c.id]
	if rate.refunds != 100 {
		t.Fatalf("refunds = %d, want 100", rate.refunds)
	}
	rate.refundStart = rate.refundStart.Add(-2 * time.Minute)
	rate.tokens = 0
	c.m.classes.mu.Unlock()
	c.m.classes.refundFrame(c.id)
	if got := c.frames(); math.Abs(got-1) > 0.01 {
		t.Fatalf("refund after the window reset: tokens = %v, want 1", got)
	}
}

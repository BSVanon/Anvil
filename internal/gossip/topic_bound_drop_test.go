package gossip

import (
	"encoding/json"
	"strings"
	"testing"
)

// An envelope whose topic is over envelopes.max_topic_bytes is dropped like a
// future-dated one: not stored, not delivered to subscribers, and not forwarded.
// An envelope on an ordinary topic, in the same fixture,
// is stored, delivered and counted as received (the control that shows the counters move).
func TestGossipOverlongTopicEnvelopeIsDropped(t *testing.T) {
	f := newFutureDropFixture(t)
	f.store.SetMaxTopicBytes(64)
	ok := f.signed("app:ok", "p", 1710000000)
	raw, _ := json.Marshal(ok)
	if disposition, err := f.m.onDataAfterClassRate(f.sender, raw, false); err != nil || disposition != dataAccepted {
		t.Fatalf("ordinary topic = %v, %v; want accepted", disposition, err)
	}
	if f.delivered.Load() != 1 || f.m.envsReceived.Load() != 1 {
		t.Fatalf("control: delivered=%d received=%d, want 1 and 1", f.delivered.Load(), f.m.envsReceived.Load())
	}

	long := f.signed("app:"+strings.Repeat("l", 100), "p", 1710000001)
	raw, _ = json.Marshal(long)
	disposition, err := f.m.onDataAfterClassRate(f.sender, raw, false)
	if err != nil || disposition != dataRejected {
		t.Fatalf("over-long topic = %v, %v; want rejected", disposition, err)
	}
	if got := f.delivered.Load(); got != 1 {
		t.Fatalf("an over-long topic was delivered: delivered=%d, want only the control's 1", got)
	}
	// Forwarding follows the received count in the handler, so a drop that leaves
	// the count where it was never reached the forward.
	if got := f.m.envsReceived.Load(); got != 1 {
		t.Fatalf("an over-long topic went on to be forwarded: received=%d, want only the control's 1", got)
	}
	if got, _ := f.store.QueryExactTopic(long.Topic, 10); len(got) != 0 {
		t.Fatalf("an over-long topic was stored: %d", len(got))
	}
	f.presenceFree(t)
}

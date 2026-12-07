package gossip

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// A live envelope refused for this node's own store fault is not delivered,
// not forwarded, not marked seen, and answered as a plain refusal.
func TestGossipStoreFaultIsNotDeliveredOrMarkedSeen(t *testing.T) {
	f := newFutureDropFixture(t)
	env := f.signed("app:fault", "p", time.Now().Unix())
	raw, _ := json.Marshal(env)
	f.store.Close() // every ingest now fails with a store fault
	disposition, err := f.m.onDataAfterClassRate(f.sender, raw, false)
	if err != nil || disposition != dataStoreFault {
		t.Fatalf("store fault = %v, %v; want dataStoreFault", disposition, err)
	}
	if f.delivered.Load() != 0 {
		t.Fatal("an envelope the store refused was delivered")
	}
	hash := envelope.HashEnvelope(env.Topic, env.Pubkey, env.Payload, env.Timestamp)
	f.m.seenMu.Lock()
	_, seen := f.m.seen[hash]
	f.m.seenMu.Unlock()
	if seen {
		t.Fatal("an envelope refused for a store fault was marked seen")
	}
	f.presenceFree(t)
	// The same wire path (handleMessage's MsgData) keeps the peer unpenalized.
	if err := f.m.onData(f.sender, raw); err != nil {
		t.Fatalf("a store fault surfaced as a peer error: %v", err)
	}
	if f.delivered.Load() != 0 {
		t.Fatal("the retry was delivered although the store still fails")
	}
}

// Catch-up stops the page at a store-refused envelope: nothing delivered, the
// cursor does not advance (no follow-up request round is counted), and the
// next scheduled catch-up retries.
func TestCatchUpStoreFaultStopsPageWithoutAdvancingCursor(t *testing.T) {
	f := newFutureDropFixture(t)
	f.m.peers[f.sender].admitted = false // a follow-up would be counted, never sent
	first := f.signed("app:cf", "one", time.Now().Unix()-5)
	second := f.signed("app:cf", "two", time.Now().Unix()-4)
	resp, _ := json.Marshal(DataResponsePayload{Topic: "app:cf", Envelopes: []*envelope.Envelope{first, second}, HasMore: true})
	f.store.Close()
	if err := f.m.onDataResponse(f.sender, f.senderPK, resp); err != nil {
		t.Fatal(err)
	}
	key := f.m.catchUpRoundKey(f.sender, "app:cf")
	f.m.mu.RLock()
	rounds := f.m.catchUpRounds[key]
	f.m.mu.RUnlock()
	if rounds != 0 {
		t.Fatalf("catch-up rounds = %d, want 0: the cursor moved past a store-refused envelope", rounds)
	}
	f.presenceFree(t)
}

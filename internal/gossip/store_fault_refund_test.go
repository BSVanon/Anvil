package gossip

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func peerBucket(m *Manager, peer string) (tokens float64, drops int, warned bool, ok bool) {
	m.peerRateMu.Lock()
	defer m.peerRateMu.Unlock()
	pr, found := m.peerRates[peer]
	if !found {
		return 0, 0, false, false
	}
	return pr.tokens, pr.dropCount, !pr.lastWarnAt.IsZero(), true
}

// A store fault gives back the one token a non-class peer's envelope took, so
// a peer is never rate-limited for this node's own storage failing.
func TestStoreFaultDoesNotSpendNonClassPeerBudget(t *testing.T) {
	f := newFutureDropFixture(t)
	raw, _ := json.Marshal(f.signed("app:refund", "p", time.Now().Unix()))
	f.store.Close()
	if err := f.m.onData(f.sender, raw); err != nil {
		t.Fatal(err)
	}
	burst := float64(f.m.rateBurst)
	if tokens, _, _, ok := peerBucket(f.m, f.sender); ok && math.Abs(tokens-burst) > 0.01 {
		t.Fatalf("bucket after one store fault = %v, want %v", tokens, burst)
	}
	// Every refund within the per-minute cap (burst refunds, the onData send
	// above included) leaves the bucket full; past the cap the charge stands,
	// which TestStoreFaultRefundsAreCappedForNonClassPeer covers.
	for i := 0; i < f.m.rateBurst-1; i++ {
		if disposition, err := f.m.onDataAfterClassRate(f.sender, raw, true); err != nil || disposition != dataStoreFault {
			t.Fatalf("send %d = %v, %v; want dataStoreFault, not a rate drop", i, disposition, err)
		}
	}
	tokens, drops, warned, ok := peerBucket(f.m, f.sender)
	if !ok || drops != 0 || warned || tokens > burst+0.01 || tokens < burst-0.5 {
		t.Fatalf("after burst faults: tokens=%v drops=%d warned=%v ok=%v", tokens, drops, warned, ok)
	}
}

// Control: with a working store accepted envelopes and rejected ones (bad
// signature) still spend their token.
func TestRateLimitStillChargesAcceptedAndRejectedEnvelopes(t *testing.T) {
	f := newFutureDropFixture(t)
	burst := float64(f.m.rateBurst)
	now := time.Now().Unix()
	for i := 0; i < 3; i++ {
		raw, _ := json.Marshal(f.signed("app:charge", string(rune('a'+i)), now))
		if d, err := f.m.onDataAfterClassRate(f.sender, raw, true); err != nil || d != dataAccepted {
			t.Fatalf("accepted send %d = %v, %v", i, d, err)
		}
	}
	tokens, _, _, _ := peerBucket(f.m, f.sender)
	if math.Abs(tokens-(burst-3)) > 0.5 {
		t.Fatalf("after 3 accepted = %v, want about %v", tokens, burst-3)
	}
	bad := f.signed("app:charge", "bad", now)
	bad.Payload = "tampered"
	raw, _ := json.Marshal(bad)
	if d, _ := f.m.onDataAfterClassRate(f.sender, raw, true); d != dataRejected {
		t.Fatalf("bad signature = %v, want rejected", d)
	}
	after, _, _, _ := peerBucket(f.m, f.sender)
	if math.Abs(after-(burst-4)) > 0.5 {
		t.Fatalf("after a rejected envelope = %v, want about %v", after, burst-4)
	}
}

type classFaultFixture struct {
	m     *Manager
	store *envelope.Store
	id    string
	key   *ec.PrivateKey
}

func newClassFaultFixture(t *testing.T) *classFaultFixture {
	t.Helper()
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	key, _ := ec.NewPrivateKey()
	id := hex.EncodeToString(key.PubKey().Compressed())
	m := NewManager(ManagerConfig{Store: store, Classes: []PeerClass{{
		Name: "private", Peers: []string{id}, ReceiveTopics: []string{"topic:"},
		RatePerSec: 0.000001, RateBurst: 100,
	}}})
	return &classFaultFixture{m: m, store: store, id: id, key: key}
}

func (c *classFaultFixture) raw(payload string) []byte {
	env := &envelope.Envelope{Type: "data", Topic: "topic:refund", Payload: payload, TTL: 300, Timestamp: time.Now().Unix()}
	env.Sign(c.key)
	raw, _ := env.Marshal()
	return raw
}

func (c *classFaultFixture) frames() float64 {
	c.m.classes.mu.Lock()
	defer c.m.classes.mu.Unlock()
	if rate := c.m.classes.rates[c.id]; rate != nil {
		return rate.tokens
	}
	return 100
}

// Live class peer: a store fault leaves the frame bucket where it was; an
// accepted envelope still spends one frame.
func TestStoreFaultDoesNotSpendClassFrame(t *testing.T) {
	c := newClassFaultFixture(t)
	if err := c.m.onData(c.id, c.raw("one")); err != nil {
		t.Fatal(err)
	}
	if got := c.frames(); math.Abs(got-99) > 0.01 {
		t.Fatalf("after one accepted envelope frames = %v, want 99", got)
	}
	c.store.Close()
	for i := 0; i < 5; i++ {
		if err := c.m.onData(c.id, c.raw(string(rune('a'+i)))); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.frames(); math.Abs(got-99) > 0.01 {
		t.Fatalf("after 5 store faults frames = %v, want 99", got)
	}
	c.m.classes.refundFrame(c.id) // never above the burst
	c.m.classes.refundFrame(c.id)
	if got := c.frames(); got > 100.0001 {
		t.Fatalf("refund exceeded the burst: %v", got)
	}
}

// Catch-up: a page that stops on a store fault gives back its one frame; a
// page with no fault keeps the charge.
func TestCatchUpPageStoreFaultRefundsItsFrame(t *testing.T) {
	c := newClassFaultFixture(t)
	topic := "topic:refund"
	respFor := func() json.RawMessage {
		env := &envelope.Envelope{Type: "data", Topic: topic, Payload: "p" + time.Now().String(), TTL: 300, Timestamp: time.Now().Unix()}
		env.Sign(c.key)
		body, _ := json.Marshal(DataResponsePayload{Topic: topic, Envelopes: []*envelope.Envelope{env}})
		return body
	}
	c.m.mu.Lock()
	c.m.classCatchUp[classCatchUpKey(c.id, topic)] = struct{}{}
	c.m.mu.Unlock()

	if err := c.m.onDataResponse(c.id, c.key.PubKey(), respFor()); err != nil {
		t.Fatal(err)
	}
	if got := c.frames(); math.Abs(got-99) > 0.01 {
		t.Fatalf("a page without a fault: frames = %v, want 99 (charge kept)", got)
	}
	c.store.Close()
	if err := c.m.onDataResponse(c.id, c.key.PubKey(), respFor()); err != nil {
		t.Fatal(err)
	}
	if got := c.frames(); math.Abs(got-99) > 0.01 {
		t.Fatalf("a page stopped on a store fault: frames = %v, want 99 (frame given back)", got)
	}
}

package api

import (
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// The resolver reads one pin per topic, not a window of recent envelopes, so
// no volume of other public envelopes on the topic, and no heartbeat flood,
// can hide or replace the rule the first signer pinned.
func TestResolverRuleSurvivesEnvelopeAndHeartbeatFlood(t *testing.T) {
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	owner, _ := ec.NewPrivateKey()
	other, _ := ec.NewPrivateKey()
	now := time.Now().Unix()
	ingest := func(key *ec.PrivateKey, topic, payload string, ts int64, durable bool, mon *envelope.Monetization) {
		t.Helper()
		env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, Timestamp: ts, Durable: durable, Monetization: mon}
		if !durable {
			env.TTL = 600
		}
		env.Sign(key)
		if err := store.Ingest(env); err != nil {
			t.Fatal(err)
		}
	}
	rule := &envelope.Monetization{Model: envelope.MonetizationToken, AuthPubkey: hex.EncodeToString(owner.PubKey().Compressed())}
	// The heartbeats carry a rule too: a rule on this topic must never resolve.
	hbRule := &envelope.Monetization{Model: envelope.MonetizationToken, AuthPubkey: hex.EncodeToString(other.PubKey().Compressed())}
	ingest(owner, "app:flood", "rule", now-100, true, rule)
	for i := 0; i < 1200; i++ {
		ingest(other, "app:flood", fmt.Sprintf("noise-%d", i), now-50+int64(i%40), i%2 == 0, nil)
		ingest(other, "mesh:heartbeat", fmt.Sprintf("hb-%d", i), now, false, hbRule)
	}
	resolver := NewTopicMonetizationResolver(store)
	got, err := resolver.ResolveChecked("app:flood")
	if err != nil || got == nil || got.Model != envelope.MonetizationToken {
		t.Fatalf("rule after flood = %+v, %v", got, err)
	}
	if hb := resolver.Resolve("mesh:heartbeat"); hb != nil {
		t.Fatalf("heartbeat topic resolved a rule: %+v", hb)
	}
}

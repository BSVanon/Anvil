package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/feeds"
	anvilgossip "github.com/BSVanon/Anvil/internal/gossip"
)

// newTestEnvelopeStore builds a real, on-disk envelope.Store for a test —
// never a stub — so the heartbeat wiring tests below exercise the actual
// accessor the wrapper functions resolve to.
func newTestEnvelopeStore(t *testing.T) *envelope.Store {
	t.Helper()
	dir, err := os.MkdirTemp("", "anvil-heartbeat-wiring-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	store, err := envelope.NewStore(dir, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func mustIngest(t *testing.T, store *envelope.Store, key *ec.PrivateKey, topic string, private bool) {
	t.Helper()
	env := &envelope.Envelope{
		Type:      "data",
		Topic:     topic,
		Payload:   `{"v":1}`,
		TTL:       60,
		Timestamp: time.Now().Unix(),
		Private:   private,
	}
	env.Sign(key)
	if err := store.Ingest(env); err != nil {
		t.Fatalf("ingest %s: %v", topic, err)
	}
}

func mustIngestFrom(t *testing.T, store *envelope.Store, key *ec.PrivateKey, topic string, origin envelope.Origin) *envelope.Envelope {
	t.Helper()
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: `{"v":1}`, TTL: 60, Timestamp: time.Now().Unix()}
	env.Sign(key)
	if err := store.IngestFrom(env, origin); err != nil {
		t.Fatalf("ingest %s: %v", topic, err)
	}
	return env
}

// TestHeartbeatTopicsFnUsesPublicAccessor proves the actual main.go wiring
// — heartbeatTopicsFn bound to a real store — never names a topic that has
// only private envelopes, the same guarantee envelope.Store.PublicTopics
// gives directly. A test that only ever calls a stub TopicsFn can't catch a
// regression where main.go's own wiring is changed back to the unfiltered
// Store.Topics; this one calls the real wrapper against a real store.
func TestHeartbeatTopicsFnUsesPublicAccessor(t *testing.T) {
	store := newTestEnvelopeStore(t)
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}

	mustIngest(t, store, key, "app:private-x", true)
	mustIngest(t, store, key, "public:topic", false)
	mustIngestFrom(t, store, key, "closed:secret", envelope.MemberOrigin())

	topicsFn := heartbeatTopicsFn(store)
	topics := topicsFn()

	if _, ok := topics["app:private-x"]; ok {
		t.Fatalf("heartbeatTopicsFn must not name a private-only topic, got %v", topics)
	}
	if _, ok := topics["closed:secret"]; ok {
		t.Fatalf("heartbeatTopicsFn must not name a protected-only topic, got %v", topics)
	}
	if _, ok := topics["public:topic"]; !ok {
		t.Fatalf("heartbeatTopicsFn should list the public topic, got %v", topics)
	}
}

// TestHeartbeatPrivateOnlyTopicsFnUsesRealAccessor proves the main.go
// wiring for PrivateOnlyTopicsFn — bound to a real store — reports a
// topic with only private envelopes as private-only, and a public topic as
// not. Same real-store rationale as TestHeartbeatTopicsFnUsesPublicAccessor.
func TestHeartbeatWithheldTopicsFnUsesRealAccessors(t *testing.T) {
	store := newTestEnvelopeStore(t)
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}

	mustIngest(t, store, key, "app:private-x", true)
	mustIngest(t, store, key, "public:topic", false)
	mustIngestFrom(t, store, key, "closed:secret", envelope.ClassOrigin(9, false))

	withheld := heartbeatWithheldTopicsFn(store)()

	if _, ok := withheld["app:private-x"]; !ok {
		t.Fatalf("withheld topics should include the private-only topic, got %v", withheld)
	}
	if _, ok := withheld["closed:secret"]; !ok {
		t.Fatalf("withheld topics should include the protected-only topic, got %v", withheld)
	}
	if _, ok := withheld["public:topic"]; ok {
		t.Fatalf("withheld topics must not include a public-ok topic, got %v", withheld)
	}
}

func TestHeartbeatOmitsProtectedTopicAndDemandFromMemberOrPrivateClass(t *testing.T) {
	for _, origin := range []envelope.Origin{envelope.MemberOrigin(), envelope.ClassOrigin(7, false)} {
		store := newTestEnvelopeStore(t)
		key, _ := ec.NewPrivateKey()
		mustIngestFrom(t, store, key, "closed:secret", origin)
		manager := anvilgossip.NewManager(anvilgossip.ManagerConfig{})
		manager.IncrDemand("closed:secret")

		var published *envelope.Envelope
		publisher := feeds.NewPublisher(key, store, func(env *envelope.Envelope) { published = env }, "node", "test", slog.Default())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		publisher.RunHeartbeat(ctx, time.Minute, feeds.HeartbeatSources{
			HeightFn: func() uint32 { return 1 }, PeersFn: func() int { return 1 },
			TopicsFn: heartbeatTopicsFn(store), DemandFn: manager.DemandMap,
			WithheldTopicsFn: heartbeatWithheldTopicsFn(store),
		})
		var heartbeat feeds.HeartbeatPayload
		if published == nil || json.Unmarshal([]byte(published.Payload), &heartbeat) != nil {
			t.Fatal("heartbeat was not published")
		}
		if len(heartbeat.Topics) != 0 || len(heartbeat.Demand) != 0 {
			t.Fatalf("protected heartbeat metadata escaped: topics=%v demand=%v", heartbeat.Topics, heartbeat.Demand)
		}
	}
}

func TestProtectedHeartbeatDemandIsNotMerged(t *testing.T) {
	store := newTestEnvelopeStore(t)
	manager := anvilgossip.NewManager(anvilgossip.ManagerConfig{})
	key, _ := ec.NewPrivateKey()
	payload, _ := json.Marshal(feeds.HeartbeatPayload{Demand: map[string]int{"closed:secret": 4}})
	heartbeat := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: string(payload), TTL: 60, Timestamp: time.Now().Unix()}
	heartbeat.Sign(key)
	if err := store.IngestFrom(heartbeat, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	mergePublicHeartbeatDemand(store, manager, heartbeat)
	if manager.TopicDemand("closed:secret") != 0 {
		t.Fatal("demand from a protected heartbeat was merged")
	}

	publicHeartbeat := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: string(payload), TTL: 60, Timestamp: time.Now().Unix() + 1}
	publicHeartbeat.Sign(key)
	if err := store.IngestFrom(publicHeartbeat, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	mergePublicHeartbeatDemand(store, manager, publicHeartbeat)
	if manager.TopicDemand("closed:secret") != 4 {
		t.Fatal("demand from a public heartbeat was not merged")
	}
}

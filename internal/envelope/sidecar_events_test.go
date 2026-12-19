package envelope

import (
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestSidecarEventOnlyForNewlyStoredEnvelope(t *testing.T) {
	for _, durable := range []bool{false, true} {
		store, err := NewStore(t.TempDir(), 3600, 65536)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		key, err := ec.NewPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		subscribed := false
		var hashes []string
		store.SetSidecarEvents(func() bool { return subscribed }, func(topic, signer string, private bool, hash func() string) {
			hashes = append(hashes, hash())
		})
		build := func(payload string, ts int64) *Envelope {
			env := &Envelope{Type: "data", Topic: "app:events", Payload: payload, TTL: 60, Timestamp: ts, Durable: durable}
			env.Sign(key)
			return env
		}
		now := time.Now().Unix()

		// Unsubscribed: stored, no event and no hash evaluation.
		if err := store.Ingest(build(`{"n":0}`, now)); err != nil || len(hashes) != 0 {
			t.Fatalf("unsubscribed ingest: err=%v events=%d", err, len(hashes))
		}
		subscribed = true

		// An identical envelope already stored is not new.
		if err := store.Ingest(build(`{"n":0}`, now)); err != nil || len(hashes) != 0 {
			t.Fatalf("duplicate durable=%v: err=%v events=%d", durable, err, len(hashes))
		}
		// A new envelope for the same key replaces the old one: event.
		if err := store.Ingest(build(`{"n":1}`, now+1)); err != nil || len(hashes) != 1 {
			t.Fatalf("new durable=%v: err=%v events=%d", durable, err, len(hashes))
		}
		// And a fresh envelope on another topic.
		other := &Envelope{Type: "data", Topic: "app:other", Payload: `{}`, TTL: 60, Timestamp: now, Durable: durable}
		other.Sign(key)
		if err := store.Ingest(other); err != nil || len(hashes) != 2 {
			t.Fatalf("other durable=%v: err=%v events=%d", durable, err, len(hashes))
		}
		if err := store.Ingest(other); err != nil || len(hashes) != 2 {
			t.Fatalf("repeat durable=%v: err=%v events=%d", durable, err, len(hashes))
		}
	}
}

// The same order ID raises an event again when its TTL, Private or Durable
// setting changed, or when the stored one had already expired.
func TestSidecarEventSeesStateChanges(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	build := func(mutate func(*Envelope)) *Envelope {
		env := &Envelope{Type: "data", Topic: "app:events", Payload: `{"n":1}`, TTL: 60, Timestamp: now}
		mutate(env)
		env.Sign(key)
		return env
	}
	cases := []struct {
		name  string
		again func(*Envelope)
		age   bool
	}{
		{"ttl", func(e *Envelope) { e.TTL = 120 }, false},
		{"private", func(e *Envelope) { e.Private = true }, false},
		{"durable", func(e *Envelope) { e.Durable = true }, false},
		{"expired prior", func(e *Envelope) {}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store, err := NewStore(t.TempDir(), 3600, 65536)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			events := 0
			store.SetSidecarEvents(func() bool { return true }, func(string, string, bool, func() string) { events++ })
			if err := store.Ingest(build(func(*Envelope) {})); err != nil || events != 1 {
				t.Fatalf("first: err=%v events=%d", err, events)
			}
			if c.age {
				store.mu.Lock()
				for _, env := range store.ephemeral {
					env.ReceivedAt = time.Now().Add(-time.Hour)
				}
				store.mu.Unlock()
			}
			if err := store.Ingest(build(c.again)); err != nil || events != 2 {
				t.Fatalf("changed: err=%v events=%d", err, events)
			}
		})
	}
}

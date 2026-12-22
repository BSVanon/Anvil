package gossip

import (
	"encoding/json"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/envelope"
)

const nullEntryTopic = "null-entry:item"

func nullEntryValid(t *testing.T, key *ec.PrivateKey) (*envelope.Envelope, json.RawMessage) {
	t.Helper()
	env := &envelope.Envelope{Type: "data", Topic: nullEntryTopic, Payload: `{}`, TTL: 300, Timestamp: time.Now().Unix()}
	env.Sign(key)
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return env, raw
}

func nullEntryResponse(topic string, entries ...json.RawMessage) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"topic": topic, "envelopes": entries, "hasMore": false})
	return raw
}

// A catch-up response whose envelope list holds a null entry is skipped like
// any invalid envelope: no panic, and a valid neighbour is still stored.
func TestCatchUpResponseNullEntryIsSkipped(t *testing.T) {
	nullEntry := json.RawMessage("null")
	cases := []struct {
		name      string
		order     string // n = null, v = valid
		wantStore int
	}{
		{"null only", "n", 0},
		{"null then valid", "nv", 1},
		{"valid then null", "vn", 1},
		{"null around valid", "nvn", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			manager := NewManager(ManagerConfig{Store: store})
			defer manager.Stop()
			key, _ := ec.NewPrivateKey()
			_, validRaw := nullEntryValid(t, key)
			var entries []json.RawMessage
			for _, c := range tc.order {
				if c == 'n' {
					entries = append(entries, nullEntry)
				} else {
					entries = append(entries, validRaw)
				}
			}
			if err := manager.onDataResponse("peer", nil, nullEntryResponse(nullEntryTopic, entries...)); err != nil {
				t.Fatal(err)
			}
			stored, err := store.QueryExactTopic(nullEntryTopic, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(stored) != tc.wantStore {
				t.Fatalf("stored %d envelopes, want %d", len(stored), tc.wantStore)
			}
		})
	}
}

// The same response through a class peer: the null entry never reaches the
// class ingest, and the accepted neighbour still advances the cursor.
func TestClassCatchUpResponseNullEntryIsSkipped(t *testing.T) {
	for _, order := range []string{"n", "nv", "vn"} {
		t.Run(order, func(t *testing.T) {
			fixture := newClassSendFixture(t)
			fixture.manager.requestCatchUp(fixture.localPeer, fixture.classID)
			<-fixture.received
			accepted := &envelope.Envelope{Type: "data", Topic: "allowed:item", Payload: `{}`, TTL: 300, Timestamp: time.Now().Unix()}
			accepted.Sign(fixture.classKey)
			validRaw, _ := json.Marshal(accepted)
			var entries []json.RawMessage
			for _, c := range order {
				if c == 'n' {
					entries = append(entries, json.RawMessage("null"))
				} else {
					entries = append(entries, validRaw)
				}
			}
			raw, _ := json.Marshal(map[string]any{"topic": "allowed:", "envelopes": entries, "hasMore": true})
			if err := fixture.manager.onDataResponse(fixture.classID, fixture.classKey.PubKey(), raw); err != nil {
				t.Fatal(err)
			}
			rounds := fixture.manager.catchUpRounds[classCatchUpKey(fixture.classID, "allowed:")]
			if want := map[string]int{"n": 0, "nv": 1, "vn": 1}[order]; rounds != want {
				t.Fatalf("catch-up rounds = %d, want %d", rounds, want)
			}
		})
	}
}

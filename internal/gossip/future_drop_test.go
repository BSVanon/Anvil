package gossip

import (
	"encoding/hex"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type futureDropFixture struct {
	m         *Manager
	store     *envelope.Store
	sender    string
	senderPK  *ec.PublicKey
	key       *ec.PrivateKey
	delivered atomic.Int32
}

func newFutureDropFixture(t *testing.T) *futureDropFixture {
	t.Helper()
	identity, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	f := &futureDropFixture{store: store, senderPK: identity.PubKey(), sender: hex.EncodeToString(identity.PubKey().Compressed())}
	f.m = NewManager(ManagerConfig{
		Wallet:       wallet.NewTestWalletForRandomKey(t),
		AllowedPeers: []string{f.sender},
		Store:        store,
		OnEnvelope:   func(*envelope.Envelope) { f.delivered.Add(1) },
	})
	f.m.peers[f.sender] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: f.senderPK, admitted: true}
	f.key, _ = ec.NewPrivateKey()
	return f
}

func (f *futureDropFixture) signed(topic, payload string, ts int64) *envelope.Envelope {
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, TTL: 600, Timestamp: ts}
	env.Sign(f.key)
	return env
}

func (f *futureDropFixture) presenceFree(t *testing.T) {
	t.Helper()
	if !f.m.presenceMu.TryLock() {
		t.Fatal("the presence lock was left held")
	}
	f.m.presenceMu.Unlock()
}

// A future-dated envelope is dropped (not stored, delivered or forwarded),
// holds no presence lock, is not marked seen, and is accepted once its time
// has come.
func TestGossipFutureDatedEnvelopeIsDroppedAndNotMarkedSeen(t *testing.T) {
	f := newFutureDropFixture(t)
	for _, topic := range []string{"app:f", "mesh:heartbeat"} {
		env := f.signed(topic, "p", time.Now().Unix()+3600)
		raw, _ := json.Marshal(env)
		disposition, err := f.m.onDataAfterClassRate(f.sender, raw, false)
		if err != nil || disposition != dataRejected {
			t.Fatalf("%s future-dated = %v, %v; want rejected", topic, disposition, err)
		}
		if f.delivered.Load() != 0 {
			t.Fatalf("%s: a dropped envelope was delivered", topic)
		}
		if got, _ := f.store.QueryExactTopic(topic, 10); len(got) != 0 {
			t.Fatalf("%s: a dropped envelope was stored", topic)
		}
		f.presenceFree(t)
		hash := envelope.HashEnvelope(env.Topic, env.Pubkey, env.Payload, env.Timestamp)
		f.m.seenMu.Lock()
		_, seen := f.m.seen[hash]
		f.m.seenMu.Unlock()
		if seen {
			t.Fatalf("%s: a dropped future-dated envelope was marked seen", topic)
		}
	}
	// The same content signed for a time that is no longer ahead is accepted.
	ok := f.signed("app:f", "p", time.Now().Unix()-5)
	raw, _ := json.Marshal(ok)
	if disposition, err := f.m.onDataAfterClassRate(f.sender, raw, false); err != nil || disposition != dataAccepted {
		t.Fatalf("on-time envelope = %v, %v; want accepted", disposition, err)
	}
}

// The same drop holds on the catch-up path, which keeps paging.
func TestCatchUpFutureDatedEnvelopeIsDroppedAndPagingContinues(t *testing.T) {
	f := newFutureDropFixture(t)
	future := f.signed("app:c", "future", time.Now().Unix()+3600)
	heartbeat := f.signed("mesh:heartbeat", "hb", time.Now().Unix()+3600)
	good := f.signed("app:c", "good", time.Now().Unix()-5)
	resp, _ := json.Marshal(DataResponsePayload{Topic: "app:c", Envelopes: []*envelope.Envelope{future, heartbeat, good}})
	if err := f.m.onDataResponse(f.sender, f.senderPK, resp); err != nil {
		t.Fatal(err)
	}
	got, _ := f.store.QueryExactTopic("app:c", 10)
	if len(got) != 1 || got[0].Payload != "good" {
		t.Fatalf("stored %d envelopes after catch-up, want only the on-time one", len(got))
	}
	if hb, _ := f.store.QueryExactTopic("mesh:heartbeat", 10); len(hb) != 0 {
		t.Fatal("a future-dated heartbeat was stored")
	}
	f.presenceFree(t)
}

// A page whose only envelope is dropped for its future date still advances
// the cursor: the next page is requested (continueCatchUp counts the round
// before it sends, so the count proves the cursor was built).
func TestCatchUpCursorAdvancesPastAFutureDatedEnvelope(t *testing.T) {
	f := newFutureDropFixture(t)
	// Not admitted, so the follow-up request is counted but never sent (the
	// fixture's peer has no session to send on).
	f.m.peers[f.sender].admitted = false
	future := f.signed("app:cur", "future", time.Now().Unix()+3600)
	resp, _ := json.Marshal(DataResponsePayload{Topic: "app:cur", Envelopes: []*envelope.Envelope{future}, HasMore: true})
	if err := f.m.onDataResponse(f.sender, f.senderPK, resp); err != nil {
		t.Fatal(err)
	}
	key := f.m.catchUpRoundKey(f.sender, "app:cur")
	f.m.mu.RLock()
	rounds := f.m.catchUpRounds[key]
	f.m.mu.RUnlock()
	if rounds != 1 {
		t.Fatalf("catch-up rounds = %d, want 1: the cursor did not advance past the dropped envelope", rounds)
	}
}

package gossip

import (
	"encoding/json"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func classTestManager(identity string, rate float64, burst int) *Manager {
	return NewManager(ManagerConfig{
		LocalInterests: []string{""},
		Classes: []PeerClass{{
			Name: "feed", Peers: []string{identity}, ReceiveTopics: []string{"allowed:"},
			RatePerSec: rate, RateBurst: burst,
		}},
	})
}

func TestClassReceivePolicyAllowsOnlyEnvelopeAndControlInput(t *testing.T) {
	manager := classTestManager("class-peer", 5, 50)
	for _, messageType := range []MessageType{MsgData, MsgDataResponse, MsgTopics} {
		if !manager.allowClassReceive("class-peer", messageType) {
			t.Fatalf("class receive refused %s", messageType)
		}
	}
	for _, messageType := range []MessageType{MsgDataRequest, MsgSHIPSync, MsgSlashWarning, MsgForward, MsgACMEChallenge, MsgHomeClaim, MsgHomeAck} {
		if manager.allowClassReceive("class-peer", messageType) {
			t.Fatalf("class receive accepted %s", messageType)
		}
	}
}

func TestClassInterestAnnouncementAndClosedAdmissionUnion(t *testing.T) {
	manager := classTestManager("class-peer", 5, 50)
	manager.unlisted = true
	announcement := manager.interestAnnouncement("class-peer")
	if len(announcement.Prefixes) != 1 || announcement.Prefixes[0] != "allowed:" || !announcement.Unlisted {
		t.Fatalf("class announcement = %+v", announcement)
	}
	allowlist := newPeerAllowlist([]string{"member"}, manager.classes)
	for _, identity := range []string{"member", "class-peer"} {
		if !allowlist.allows(identity) {
			t.Fatalf("closed admission refused %q", identity)
		}
	}
	if allowlist.allows("stranger") {
		t.Fatal("closed admission accepted stranger")
	}
}

func TestClassPeerIsExemptFromMeshCap(t *testing.T) {
	classKey, _ := ec.NewPrivateKey()
	ordinaryKey, _ := ec.NewPrivateKey()
	classID := classKey.PubKey().ToDERHex()
	ordinaryID := ordinaryKey.PubKey().ToDERHex()
	manager := NewManager(ManagerConfig{
		MaxPeers: 1,
		Classes:  []PeerClass{{Name: "feed", Peers: []string{classID}, ReceiveTopics: []string{"allowed:"}}},
	})
	manager.peers[ordinaryID] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: ordinaryKey.PubKey(), admitted: true}
	classPeer := &MeshPeer{Peer: &auth.Peer{}, IdentityPK: classKey.PubKey()}
	manager.peers[classID] = classPeer
	if err := manager.admitPeer(classPeer, 0); err != nil {
		t.Fatalf("class peer was not cap-exempt: %v", err)
	}
}

func TestClassEnvelopeTopicsAndRate(t *testing.T) {
	manager := classTestManager("class-peer", 0.000001, 2)
	manager.classes.byPeer["second-peer"] = manager.classes.byPeer["class-peer"]
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	received := 0
	manager.onEnvelope = func(*envelope.Envelope) { received++ }
	makeRaw := func(topic string, timestamp int64) json.RawMessage {
		env := &envelope.Envelope{Type: "data", Topic: topic, Payload: `{}`, TTL: 60, Timestamp: timestamp}
		env.Sign(key)
		raw, marshalErr := env.Marshal()
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return raw
	}

	_ = manager.onData("class-peer", makeRaw("other", 1))
	_ = manager.onData("class-peer", makeRaw("allowed:one", 2))
	_ = manager.onData("class-peer", makeRaw("allowed:two", 3))
	_ = manager.onData("class-peer", makeRaw("allowed:three", 4))
	_ = manager.onData("second-peer", makeRaw("allowed:other-peer", 5))
	if received != 2 {
		t.Fatalf("received = %d, want 2 accepted envelopes (off-topic spent the first peer's token)", received)
	}
	stats := manager.ClassStats()
	if len(stats) != 1 || stats[0].Accepted != 2 || stats[0].OffTopic != 1 || stats[0].Dropped != 3 || stats[0].Throttled != 2 {
		t.Fatalf("class stats = %+v, want accepted=2 off_topic=1 dropped=3 throttled=2", stats)
	}
}

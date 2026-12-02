package gossip

import (
	"fmt"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/withheld"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func withheldValue(name string) uint64 { return withheld.Snapshot()[name] }

func requireWithheldDelta(t *testing.T, name string, before, want uint64) {
	t.Helper()
	if got := withheldValue(name); got != before+want {
		t.Fatalf("%s delta = %d, want %d", name, got-before, want)
	}
}

func TestSHIPCountsOnlyPerEntryRefusals(t *testing.T) {
	directory, err := overlay.NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	classKey, _ := ec.NewPrivateKey()
	classID := fmt.Sprintf("%x", classKey.PubKey().Compressed())
	manager := NewManager(ManagerConfig{OverlayDir: directory, Classes: []PeerClass{{
		Name: "class", Peers: []string{classID}, ReceiveTopics: []string{"topic:"}, Exposure: "public",
	}}})
	before := withheldValue("ship")
	manager.announceSHIP(nil, classID)
	requireWithheldDelta(t, "ship", before, 0)

	before = withheldValue("ship")
	entries := []shipEgressEntry{
		{info: SHIPPeerInfo{IdentityPub: "first", Topic: "topic:first"}, floor: envelope.EgressMembersOnly},
		{info: SHIPPeerInfo{IdentityPub: "second", Topic: "topic:second"}, floor: envelope.EgressMembersOnly},
	}
	if selected := manager.selectSHIPForDestination(entries, "open-peer"); len(selected) != 0 {
		t.Fatalf("selected protected SHIP entries: %+v", selected)
	}
	requireWithheldDelta(t, "ship", before, 2)
}

func TestEveryGossipFamilyMovesOnlyItsWithheldCounter(t *testing.T) {
	t.Run("envelope_push", func(t *testing.T) {
		before := withheldValue("envelope_push")
		harness := newEgressPropertyHarness(t, propertyPrivateClass, true)
		key, _ := ec.NewPrivateKey()
		env := &envelope.Envelope{Type: "data", Topic: "topic:item", Payload: "protected", TTL: 300, Timestamp: time.Now().Unix()}
		env.Sign(key)
		if !harness.ingestSource(env) {
			t.Fatal("private-class envelope was not ingested")
		}
		requireWithheldDelta(t, "envelope_push", before, 1)
	})

	t.Run("envelope_pull", func(t *testing.T) {
		before := withheldValue("envelope_pull")
		store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		key, _ := ec.NewPrivateKey()
		env := &envelope.Envelope{Type: "data", Topic: "topic:denied:item", Payload: "public-but-policy-denied", TTL: 300, Timestamp: time.Now().Unix()}
		env.Sign(key)
		if err := store.IngestFrom(env, envelope.OpenOrigin()); err != nil {
			t.Fatal(err)
		}
		m := NewManager(ManagerConfig{Store: store, Classes: []PeerClass{{
			Name: "filtered", Peers: []string{"class-peer"}, ReceiveTopics: []string{"topic:"},
			SendTopics: []string{"topic:"}, SendDenyTopics: []string{"topic:denied:"}, Exposure: "public",
		}}})
		if got := m.queryCatchUpEnvelopes("topic", 10, envelope.PageCursor{}, "class-peer"); len(got) != 0 {
			t.Fatalf("class catch-up returned %d policy-denied envelopes", len(got))
		}
		requireWithheldDelta(t, "envelope_pull", before, 1)
	})

	for _, tc := range []struct {
		name string
		path sendPath
	}{
		{"ship", sendSHIP},
		{"messagebox", sendMessage},
		{"tx_relay", sendTransaction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := withheldValue(tc.name)
			m := NewManager(ManagerConfig{})
			if m.allowNonEnvelopeItemSend("open", tc.path, envelope.EgressMembersOnly) {
				t.Fatal("protected item allowed to open destination")
			}
			requireWithheldDelta(t, tc.name, before, 1)
		})
	}

	t.Run("pex", func(t *testing.T) {
		before := withheldValue("pex")
		key, _ := ec.NewPrivateKey()
		env := &envelope.Envelope{
			Type: "data", Topic: "mesh:heartbeat", Payload: `{"mesh_url":"wss://peer.example/mesh"}`,
			TTL: 300, Timestamp: time.Now().Unix(),
		}
		env.Sign(key)
		m := NewManager(ManagerConfig{PeerExchange: true})
		m.observePeerAdvert(env, envelope.EgressMembersOnly)
		requireWithheldDelta(t, "pex", before, 1)
	})

	t.Run("acme", func(t *testing.T) {
		before := withheldValue("acme")
		m, target, _ := newFloorWriterHarness(t, false)
		m.peers[target.identity] = &MeshPeer{Peer: target.peer, IdentityPK: target.identityPK, admitted: true}
		if sent := m.BroadcastACMEChallenge("key", []byte("value"), time.Now().Add(time.Minute)); sent != 0 {
			t.Fatalf("ACME sent to %d open peers", sent)
		}
		requireWithheldDelta(t, "acme", before, 1)
	})
}

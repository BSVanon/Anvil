package overlay

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestSHIPOriginFirstPostUpgradeArrivalAndDomainBinding(t *testing.T) {
	directory, err := NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	identity, topic := "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "topic"
	entry := &PeerEntry{
		IdentityPub: identity, Domain: "first.example", Topic: topic, TxID: "gossip",
		DiscoveredAt: time.Now(), LastSeen: time.Now(),
	}
	raw, _ := json.Marshal(entry)
	if err := directory.db.Put(shipKey(topic, identity), raw, nil); err != nil {
		t.Fatal(err)
	}
	if got := directory.SHIPFloor(identity, entry.Domain, topic); got != envelope.EgressMembersOnly {
		t.Fatalf("untagged floor = %d, want members_only", got)
	}
	if err := directory.AddSHIPPeerFromGossipOrigin(identity, entry.Domain, "node", "1", topic, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	if got := directory.SHIPFloor(identity, entry.Domain, topic); got != envelope.EgressPublicOK {
		t.Fatalf("first post-upgrade floor = %d, want public_ok", got)
	}
	if err := directory.AddSHIPPeerFromGossipOrigin(identity, entry.Domain, "renamed", "2", topic, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	if got := directory.SHIPFloor(identity, entry.Domain, topic); got != envelope.EgressPublicOK {
		t.Fatalf("same-domain refresh changed first tag: %d", got)
	}
	if err := directory.AddSHIPPeerFromGossipOrigin(identity, "changed.example", "renamed", "3", topic, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	if got := directory.SHIPFloor(identity, "changed.example", topic); got != envelope.EgressMembersOnly {
		t.Fatalf("changed-domain floor = %d, want members_only", got)
	}
	stale, _ := encodeSHIPOrigin("other.example", envelope.EgressPublicOK)
	if err := directory.db.Put(shipOriginKey(shipKey(topic, identity)), stale, nil); err != nil {
		t.Fatal(err)
	}
	if got := directory.SHIPFloor(identity, "changed.example", topic); got != envelope.EgressMembersOnly {
		t.Fatalf("stale-domain side record floor = %d, want members_only", got)
	}
}

func TestSHIPOriginWritesOnlyWhenFloorChanges(t *testing.T) {
	directory, err := NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	writes := 0
	directory.shipOriginWriteHook = func() { writes++ }
	identity := "02cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	for arrival := 0; arrival <= 100; arrival++ {
		if err := directory.AddSHIPPeerFromGossipOrigin(identity, "peer.example", "node", "1", "topic", envelope.OpenOrigin()); err != nil {
			t.Fatal(err)
		}
	}
	if writes != 1 {
		t.Fatalf("side-record writes = %d, want 1 over first arrival and 100 unchanged refreshes", writes)
	}
}

func TestSHIPOriginPublicWinsForSameDomain(t *testing.T) {
	directory, err := NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	writes := 0
	directory.shipOriginWriteHook = func() { writes++ }
	identity := "02dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	if err := directory.AddSHIPPeerFromGossipOrigin(identity, "peer.example", "node", "1", "topic", envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	writes = 0
	if err := directory.AddSHIPPeerFromGossipOrigin(identity, "peer.example", "node", "1", "topic", envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	if floor := directory.SHIPFloor(identity, "peer.example", "topic"); floor != envelope.EgressPublicOK || writes != 1 {
		t.Fatalf("public promotion floor/writes = %d/%d, want %d/1", floor, writes, envelope.EgressPublicOK)
	}
	writes = 0
	if err := directory.AddSHIPPeerFromGossipOrigin(identity, "peer.example", "node", "1", "topic", envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	if floor := directory.SHIPFloor(identity, "peer.example", "topic"); floor != envelope.EgressPublicOK || writes != 0 {
		t.Fatalf("member refresh floor/writes = %d/%d, want %d/0", floor, writes, envelope.EgressPublicOK)
	}
}

func TestUntaggedSHIPFirstMemberArrivalStaysProtected(t *testing.T) {
	directory, err := NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	identity := "02eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	entry := &PeerEntry{IdentityPub: identity, Domain: "peer.example", Topic: "topic", LastSeen: time.Now()}
	raw, _ := json.Marshal(entry)
	if err := directory.db.Put(shipKey("topic", identity), raw, nil); err != nil {
		t.Fatal(err)
	}
	if err := directory.AddSHIPPeerFromGossipOrigin(identity, entry.Domain, "node", "1", entry.Topic, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	if floor := directory.SHIPFloor(identity, entry.Domain, entry.Topic); floor != envelope.EgressMembersOnly {
		t.Fatalf("untagged member arrival floor = %d, want members_only", floor)
	}
}

func TestSHIPOriginPrefixOutsideLegacyRange(t *testing.T) {
	if bytes.HasPrefix(prefixSHIPOrigin, prefixSHIP) {
		t.Fatalf("origin prefix %q is inside v3.8.0 ship iterator range %q", prefixSHIPOrigin, prefixSHIP)
	}
}

func TestSHIPPruneDeletesOriginInSameBatch(t *testing.T) {
	directory, err := NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	identity, topic, domain := "02bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "topic", "peer.example"
	if err := directory.AddSHIPPeerFromGossipOrigin(identity, domain, "node", "1", topic, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	primary := shipKey(topic, identity)
	stored, err := directory.db.Get(primary, nil)
	if err != nil {
		t.Fatal(err)
	}
	var entry PeerEntry
	if json.Unmarshal(stored, &entry) != nil {
		t.Fatal("decode stored entry")
	}
	entry.LastSeen = time.Now().Add(-2 * time.Hour)
	entry.DiscoveredAt = entry.LastSeen
	stored, _ = json.Marshal(&entry)
	if err := directory.db.Put(primary, stored, nil); err != nil {
		t.Fatal(err)
	}
	directory.ttl = time.Hour
	if got := directory.SweepExpired(); got != 1 {
		t.Fatalf("SweepExpired() = %d, want 1", got)
	}
	if _, err := directory.db.Get(primary, nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("primary after prune: %v", err)
	}
	if _, err := directory.db.Get(shipOriginKey(primary), nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("origin after prune: %v", err)
	}
}

func TestGossipClaimNeverEvictsOrShadowsSelfRegisteredEntry(t *testing.T) {
	directory, err := NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	const self, other, domain, topic = "02aa", "03bb", "https://node.example", "topic"
	selfEntry := &PeerEntry{IdentityPub: self, Domain: domain, Topic: topic, TxID: "self-registered", DiscoveredAt: time.Now()}
	if err := directory.putSHIP(selfEntry, envelope.EgressPublicOK); err != nil {
		t.Fatal(err)
	}
	for _, identity := range []string{other, self} {
		err := directory.AddSHIPPeerFromGossipOrigin(identity, domain, "x", "1", topic, envelope.OpenOrigin())
		if !errors.Is(err, ErrSelfDomainClaim) {
			t.Fatalf("origin claim by %s: err = %v, want ErrSelfDomainClaim", identity, err)
		}
		if err := directory.AddSHIPPeerFromGossip(identity, domain, "x", "1", topic); !errors.Is(err, ErrSelfDomainClaim) {
			t.Fatalf("legacy claim by %s: err = %v, want ErrSelfDomainClaim", identity, err)
		}
	}
	// A claim for another topic or domain is unaffected and evicts nothing.
	if err := directory.AddSHIPPeerFromGossipOrigin(other, "other.example", "x", "1", topic, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	// A direct (non-gossip) write by another key never removes the self entry.
	direct := &PeerEntry{IdentityPub: other, Domain: domain, Topic: topic, TxID: "chain", DiscoveredAt: time.Now()}
	if err := directory.putSHIP(direct, envelope.EgressPublicOK); err != nil {
		t.Fatal(err)
	}
	entries, _ := directory.LookupSHIPByTopic(topic)
	found := false
	for _, e := range entries {
		if e.IdentityPub == self && e.TxID == "self-registered" {
			found = true
		}
	}
	if !found {
		t.Fatalf("self entry gone: %+v", entries)
	}
}

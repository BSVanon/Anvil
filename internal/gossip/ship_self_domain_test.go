package gossip

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type selfDomainFixture struct {
	directory  *overlay.Directory
	manager    *Manager
	nodeID     string
	attackerID string
}

// newSelfDomainFixture builds a fresh directory and manager holding only this
// node's own SHIP entry, so each assertion starts from the same clean state.
func newSelfDomainFixture(t *testing.T, domain, topic string) *selfDomainFixture {
	t.Helper()
	return newSelfDomainFixtureTTL(t, domain, topic, overlay.DefaultSHIPTTL)
}

func newSelfDomainFixtureTTL(t *testing.T, domain, topic string, ttl time.Duration) *selfDomainFixture {
	t.Helper()
	directory, err := overlay.NewDirectoryWithTTL(t.TempDir(), ttl)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	nodeKey, _ := ec.NewPrivateKey()
	attackerKey, _ := ec.NewPrivateKey()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := overlay.Bootstrap(directory, nodeKey, domain, "n", "1", []string{topic}, logger); err != nil {
		t.Fatal(err)
	}
	nodeID := fmt.Sprintf("%x", nodeKey.PubKey().Compressed())
	manager := NewManager(ManagerConfig{OverlayDir: directory, IdentityKey: nodeKey, LocalPubkeys: []string{nodeID}})
	t.Cleanup(manager.Stop)
	return &selfDomainFixture{
		directory: directory, manager: manager,
		nodeID:     nodeID,
		attackerID: fmt.Sprintf("%x", attackerKey.PubKey().Compressed()),
	}
}

func (f *selfDomainFixture) requireOnlySelf(t *testing.T, domain, topic string) {
	t.Helper()
	entries, err := f.directory.LookupSHIPByTopic(topic)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].IdentityPub != f.nodeID || entries[0].Domain != domain || entries[0].TxID != "self-registered" {
		t.Fatalf("directory after claim = %+v, want only the self entry", entries)
	}
}

// A peer's unsigned SHIP claim that names this node's own domain and topic,
// under any key, must not evict, replace or shadow the node's own entry, and
// must not travel onward. Each path is asserted on its own fresh fixture.
func TestSHIPClaimNamingOwnDomainKeepsSelfEntryAndIsDropped(t *testing.T) {
	const domain, topic = "https://node.example", "anvil:mainnet"
	t.Run("sync handler", func(t *testing.T) {
		f := newSelfDomainFixture(t, domain, topic)
		claims := []SHIPPeerInfo{{IdentityPub: f.attackerID, Domain: domain, Topic: topic}}
		raw, _ := json.Marshal(SHIPSyncPayload{Peers: claims})
		if err := f.manager.onSHIPSync("sender", raw); err != nil {
			t.Fatal(err)
		}
		f.requireOnlySelf(t, domain, topic)
	})
	t.Run("store and select", func(t *testing.T) {
		f := newSelfDomainFixture(t, domain, topic)
		claims := []SHIPPeerInfo{{IdentityPub: f.attackerID, Domain: domain, Topic: topic}}
		added, forward := f.manager.storeAndSelectSHIP(claims, envelope.OpenOrigin())
		if added != 0 || len(forward) != 0 {
			t.Fatalf("own-domain claim added=%d forward=%+v, want dropped", added, forward)
		}
		f.requireOnlySelf(t, domain, topic)
	})
}

// Other spellings of our origin and other topics are dropped and not
// forwarded either; a different host still stores and forwards.
func TestSHIPClaimVariantsOfOwnOriginAreDroppedNotForwarded(t *testing.T) {
	const domain, topic = "https://node.example", "anvil:mainnet"
	for _, claim := range []SHIPPeerInfo{
		{Domain: "https://NODE.example", Topic: topic},
		{Domain: "https://node.example/", Topic: topic},
		{Domain: "https://node.example:443", Topic: topic},
		{Domain: domain, Topic: "other"},
	} {
		f := newSelfDomainFixture(t, domain, topic)
		claim.IdentityPub = f.attackerID
		added, forward := f.manager.storeAndSelectSHIP([]SHIPPeerInfo{claim}, envelope.OpenOrigin())
		if added != 0 || len(forward) != 0 {
			t.Fatalf("claim %+v added=%d forward=%+v, want dropped", claim, added, forward)
		}
		f.requireOnlySelf(t, domain, topic)
		if other, _ := f.directory.LookupSHIPByTopic("other"); len(other) != 0 {
			t.Fatalf("claim %+v left %+v on topic other", claim, other)
		}
	}
	f := newSelfDomainFixture(t, domain, topic)
	other := SHIPPeerInfo{IdentityPub: f.attackerID, Domain: "https://other.example", Topic: topic}
	if added, _ := f.manager.storeAndSelectSHIP([]SHIPPeerInfo{other}, envelope.OpenOrigin()); added != 1 {
		t.Fatalf("a different host stored %d, want 1", added)
	}
}

// The self entry stays in the re-announce set (what ReannounceToAll sends)
// after the directory's expiry sweep has run on entries past the TTL: a gossip
// entry of the same age is swept, the self entry is not.
func TestSelfEntryStaysInReannounceSetAfterSweep(t *testing.T) {
	const domain, topic = "https://node.example", "anvil:mainnet"
	f := newSelfDomainFixtureTTL(t, domain, topic, time.Millisecond)
	if err := f.directory.AddSHIPPeerFromGossipOrigin(f.attackerID, "https://peer.example", "p", "1", topic, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if swept := f.directory.SweepExpired(); swept != 1 {
		t.Fatalf("SweepExpired removed %d, want only the aged gossip entry", swept)
	}
	entries := f.manager.allSHIPEgressEntries(true)
	if len(entries) != 1 || entries[0].info.IdentityPub != f.nodeID || entries[0].info.Domain != domain {
		t.Fatalf("re-announce set = %+v, want the self entry", entries)
	}
}

// local_pubkeys may be written uncompressed or upper-case; claims arrive in
// compressed form, so the stored key is canonical and both the claim drop and
// the public-floor promotion match it.
func TestLocalPubkeysAreCanonicalizedForClaimsAndFloorPromotion(t *testing.T) {
	directory, err := overlay.NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	nodeKey, _ := ec.NewPrivateKey()
	appKey, _ := ec.NewPrivateKey()
	appID := fmt.Sprintf("%x", appKey.PubKey().Compressed())
	uncompressed := strings.ToUpper(fmt.Sprintf("%x", appKey.PubKey().Uncompressed()))
	manager := NewManager(ManagerConfig{
		OverlayDir: directory, IdentityKey: nodeKey,
		LocalPubkeys: []string{" " + uncompressed + " ", "not-a-key"},
	})
	t.Cleanup(manager.Stop)
	if _, ok := manager.localPubkeys[appID]; !ok {
		t.Fatalf("localPubkeys = %v, want the compressed form of the uncompressed entry", manager.localPubkeys)
	}
	if _, ok := manager.localPubkeys["not-a-key"]; !ok {
		t.Fatalf("an invalid entry must be kept as typed: %v", manager.localPubkeys)
	}

	claims := []SHIPPeerInfo{{IdentityPub: appID, Domain: "evil.example", Topic: "topic"}}
	raw, _ := json.Marshal(SHIPSyncPayload{Peers: claims})
	if err := manager.onSHIPSync("sender", raw); err != nil {
		t.Fatal(err)
	}
	if entries, _ := directory.LookupSHIPByTopic("topic"); len(entries) != 0 {
		t.Fatalf("claim for an uncompressed local key was stored: %+v", entries)
	}

	if err := directory.AddSHIPPeerFromGossipOrigin(appID, "app.example", "n", "1", "topic", envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	entries := manager.allSHIPEgressEntries(true)
	if len(entries) != 1 || entries[0].floor != envelope.EgressPublicOK {
		t.Fatalf("local-only entries = %+v, want the app key promoted to the public floor", entries)
	}
	forwarded := manager.forwardedSHIPEgressEntries([]SHIPPeerInfo{{IdentityPub: appID, Domain: "app.example", Topic: "topic"}})
	if len(forwarded) != 1 || forwarded[0].floor != envelope.EgressPublicOK {
		t.Fatalf("forwarded floor = %+v, want public_ok", forwarded)
	}
}

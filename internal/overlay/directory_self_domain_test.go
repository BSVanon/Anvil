package overlay

import (
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const selfDomain, selfTopic = "https://node.example", "t"

func bootstrapSelf(t *testing.T, d *Directory) *ec.PrivateKey {
	t.Helper()
	key := testKey()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := Bootstrap(d, key, selfDomain, "n", "1", []string{selfTopic}, logger); err != nil {
		t.Fatal(err)
	}
	return key
}

func onlySelfEntry(t *testing.T, d *Directory, topic string) {
	t.Helper()
	entries, err := d.LookupSHIPByTopic(topic)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].TxID != selfRegisteredTxID || entries[0].Domain != selfDomain {
		t.Fatalf("topic %q holds %+v, want only the self entry", topic, entries)
	}
}

// The self entry is never swept, however old; a foreign claim for our domain
// is still refused afterwards, the re-announce set still lists it, and a
// gossip entry past the TTL is still swept.
func TestSweepExpiredNeverRemovesSelfEntry(t *testing.T) {
	d := tmpDirectory(t)
	bootstrapSelf(t, d)
	if err := d.AddSHIPPeerFromGossipOrigin("03bb", "https://peer.example", "p", "1", selfTopic, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	d.ttl = time.Millisecond
	time.Sleep(20 * time.Millisecond)
	if removed := d.SweepExpired(); removed != 1 {
		t.Fatalf("SweepExpired removed %d, want only the aged gossip entry", removed)
	}
	onlySelfEntry(t, d, selfTopic)
	err := d.AddSHIPPeerFromGossipOrigin("03cc", selfDomain, "x", "1", selfTopic, envelope.OpenOrigin())
	if !errors.Is(err, ErrSelfDomainClaim) {
		t.Fatalf("claim after sweep: err = %v, want ErrSelfDomainClaim", err)
	}
	listed := 0
	d.ForEachSHIPWithOrigin(func(_, domain, _, _, _ string, floor envelope.EgressFloor) bool {
		if domain == selfDomain && floor == envelope.EgressPublicOK {
			listed++
		}
		return true
	})
	if listed != 1 {
		t.Fatalf("re-announce source lists %d self entries, want 1", listed)
	}
}

// Boot cleanup keeps a self entry the configuration names, however old, and
// removes one it no longer names.
func TestCleanupOnBootKeepsNamedSelfEntryAndRemovesUnnamed(t *testing.T) {
	d := tmpDirectory(t)
	key := bootstrapSelf(t, d)
	id := hex.EncodeToString(key.PubKey().Compressed())
	d.ttl = time.Millisecond
	time.Sleep(20 * time.Millisecond)
	if n := d.CleanupOnBoot(map[string]string{selfDomain: id}, nil); n != 0 {
		t.Fatalf("cleanup removed %d, want the named self entry kept", n)
	}
	onlySelfEntry(t, d, selfTopic)
	if n := d.CleanupOnBoot(map[string]string{"https://moved.example": id}, nil); n != 1 {
		t.Fatalf("cleanup removed %d, want the unnamed self entry removed", n)
	}
	if d.CountSHIP() != 0 {
		t.Fatalf("directory still holds %d entries", d.CountSHIP())
	}
}

// Another spelling of our origin, or our origin on a topic we never
// registered, is refused too; a different host still stores.
func TestGossipClaimVariantsOfOwnOriginAreRefused(t *testing.T) {
	d := tmpDirectory(t)
	bootstrapSelf(t, d)
	for _, claim := range []struct{ domain, topic string }{
		{"https://NODE.example", selfTopic},
		{"https://node.example/", selfTopic},
		{"https://node.example:443", selfTopic},
		{"HTTPS://Node.Example:443/", selfTopic},
		{selfDomain, "other"},
		{"https://NODE.example:443/", "other"},
	} {
		err := d.AddSHIPPeerFromGossipOrigin("03bb", claim.domain, "x", "1", claim.topic, envelope.OpenOrigin())
		if !errors.Is(err, ErrSelfDomainClaim) {
			t.Fatalf("claim %+v: err = %v, want ErrSelfDomainClaim", claim, err)
		}
		if err := d.AddSHIPPeerFromGossip("03bb", claim.domain, "x", "1", claim.topic); !errors.Is(err, ErrSelfDomainClaim) {
			t.Fatalf("legacy claim %+v: err = %v, want ErrSelfDomainClaim", claim, err)
		}
	}
	onlySelfEntry(t, d, selfTopic)
	if other, _ := d.LookupSHIPByTopic("other"); len(other) != 0 {
		t.Fatalf("topic other holds %+v", other)
	}
	for _, domain := range []string{"https://node.example:8443", "http://node.example", "https://sub.node.example", "https://node.example/x"} {
		if err := d.AddSHIPPeerFromGossipOrigin("03bb", domain, "x", "1", selfTopic, envelope.OpenOrigin()); err != nil {
			t.Fatalf("different origin %q refused: %v", domain, err)
		}
	}
}

func TestNormalizeSHIPOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://NODE.example":     "https://node.example",
		"https://node.example/":    "https://node.example",
		"https://node.example:443": "https://node.example",
		"http://node.example:80/":  "http://node.example",
		"http://node.example:443":  "http://node.example:443",
		"https://node.example:80":  "https://node.example:80",
		"https://node.example/a/":  "https://node.example/a",
		"https://[::1]:443/":       "https://[::1]",
		"Node.Example/":            "node.example",
		"  https://Node.example  ": "https://node.example",
		"127.0.0.1:8080":           "127.0.0.1:8080",
	} {
		if got := normalizeSHIPOrigin(in); got != want {
			t.Errorf("normalizeSHIPOrigin(%q) = %q, want %q", in, got, want)
		}
	}
}

package config

import (
	"strings"
	"testing"
)

const classTestPeer = "0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66"

func TestMeshClassConfigDefaultsAndPeerURL(t *testing.T) {
	cfg, err := Parse([]byte(`
[mesh]
max_peers = 64
[[mesh.classes]]
name = "feed"
peers = ["` + classTestPeer + `@wss://peer.example/mesh"]
receive_topics = ["tm_", "anvil:catalog"]
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Mesh.Classes) != 1 {
		t.Fatalf("classes = %d, want 1", len(cfg.Mesh.Classes))
	}
	class := cfg.Mesh.Classes[0]
	if class.RatePerSec != 5 || class.RateBurst != 50 {
		t.Fatalf("class defaults = %v/%d, want 5/50", class.RatePerSec, class.RateBurst)
	}
	identity, endpoint, err := ParseMeshClassPeer(class.Peers[0])
	if err != nil || identity != classTestPeer || endpoint != "wss://peer.example/mesh" {
		t.Fatalf("parsed peer = %q %q, %v", identity, endpoint, err)
	}
}

func TestMeshClassConfigRejectsPolicyAndMembershipConflicts(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"send policy", "send_topics = [\"private:\"]", "unknown key"},
		{"allowed peer", "", "also in mesh.allowed_peers"},
		{"in two classes", "[[mesh.classes]]\nname = \"second\"\npeers = [\"" + classTestPeer + "\"]\nreceive_topics = [\"b\"]", "in both"},
		{"insecure URL", "", "must use a wss://"},
		{"invalid identity", "", "not a valid compressed public key"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			peer := classTestPeer
			allowed := ""
			if test.name == "allowed peer" {
				allowed = "allowed_peers = [\"" + classTestPeer + "\"]\n"
			}
			if test.name == "insecure URL" {
				peer += "@ws://peer.example/mesh"
			}
			if test.name == "invalid identity" {
				peer = "02bad"
			}
			_, err := Parse([]byte("[mesh]\nmax_peers = 64\n" + allowed +
				"[[mesh.classes]]\nname = \"feed\"\npeers = [\"" + peer + "\"]\nreceive_topics = [\"a\"]\n" + test.body))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want substring %q", err, test.want)
			}
		})
	}
}

func TestFoundryDoesNotAcceptMeshClassKeys(t *testing.T) {
	cfg, err := Parse([]byte("[foundry]\nunlisted = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mesh.Unlisted || len(cfg.Mesh.Classes) != 0 {
		t.Fatalf("deprecated [foundry] enabled mesh policy: %+v", cfg.Mesh)
	}
}

func TestMeshClassConfigRejectsNonFiniteRates(t *testing.T) {
	for _, setting := range []string{
		"rate_per_sec = nan",
		"rate_per_sec = inf",
		"rate_per_sec = -inf",
		"rate_burst = nan",
		"rate_burst = inf",
	} {
		t.Run(setting, func(t *testing.T) {
			_, err := Parse([]byte("[mesh]\nmax_peers = 64\n[[mesh.classes]]\nname = \"feed\"\npeers = [\"" + classTestPeer + "\"]\nreceive_topics = [\"a\"]\n" + setting + "\n"))
			if err == nil {
				t.Fatalf("accepted non-finite class setting %q", setting)
			}
		})
	}
}

func TestFoundryRetainsLegacyFieldTypesButUsesOnlySeeds(t *testing.T) {
	if _, err := Parse([]byte("[foundry]\nrate_burst = \"bad\"\n")); err == nil {
		t.Fatal("malformed legacy foundry field did not retain its type error")
	}
	cfg, err := Parse([]byte("[foundry]\npeer_exchange = false\nmax_peers = 1\nrate_per_sec = 99\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Mesh.PeerExchange || cfg.Mesh.MaxPeers != 64 || cfg.Mesh.RatePerSec != 0 {
		t.Fatalf("non-seed foundry fields changed effective mesh config: %+v", cfg.Mesh)
	}
}

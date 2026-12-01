package config

import (
	"encoding/json"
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
	if class.Exposure != "private" {
		t.Fatalf("class exposure = %q, want private", class.Exposure)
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
		{"unknown key", "typo = true", "unknown key"},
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

func TestMeshClassConfigSendPolicy(t *testing.T) {
	base := "[mesh]\nmax_peers = 64\n[[mesh.classes]]\nname = \"policy\"\npeers = [\"" + classTestPeer + "\"]\nreceive_topics = [\"app:receive:\"]\n"
	tests := []struct {
		name string
		body string
		want string
	}{
		{"round trip", "send_topics = [\"app:\"]\nsend_deny_topics = [\"app:private:\"]\nexposure = \"public\"\n", ""},
		{"blank send prefix", "send_topics = [\"\"]\n", "mesh.classes[0].send_topics[0] must not be empty"},
		{"blank deny prefix", "send_deny_topics = [\"\"]\n", "mesh.classes[0].send_deny_topics[0] must not be empty"},
		{"send prefix whitespace", "send_topics = [\"app:private: \"]\nexposure = \"private\"\n", "mesh.classes[0].send_topics[0] must not have leading or trailing whitespace"},
		{"deny prefix whitespace", "send_deny_topics = [\" app:private:\"]\n", "mesh.classes[0].send_deny_topics[0] must not have leading or trailing whitespace"},
		{"empty exposure", "exposure = \"\"\n", "mesh.classes: exposure must be \"private\" or \"public\""},
		{"blank exposure", "exposure = \" \"\n", "mesh.classes: exposure must be \"private\" or \"public\""},
		{"exposure type", "exposure = 1\n", "mesh.classes: exposure must be \"private\" or \"public\""},
		{"send requires exposure", "send_topics = [\"app:\"]\n", "mesh.classes[0].exposure must be explicitly set"},
		{"unknown exposure", "exposure = \"shared\"\n", "mesh.classes[0].exposure"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := Parse([]byte(base + test.body))
			if test.want != "" {
				if err == nil || !strings.Contains(err.Error(), test.want) {
					t.Fatalf("error = %v, want substring %q", err, test.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			class := cfg.Mesh.Classes[0]
			if got := class.SendTopics; len(got) != 1 || got[0] != "app:" {
				t.Fatalf("send_topics = %v", got)
			}
			if got := class.SendDenyTopics; len(got) != 1 || got[0] != "app:private:" {
				t.Fatalf("send_deny_topics = %v", got)
			}
			if class.Exposure != "public" {
				t.Fatalf("exposure = %q, want public", class.Exposure)
			}
		})
	}
}

func TestMeshClassConfigProgrammaticAndJSONSendExposure(t *testing.T) {
	for _, exposure := range []string{"private", "public"} {
		t.Run(exposure, func(t *testing.T) {
			mesh := MeshConfig{Classes: []MeshClassConfig{{
				Name: "policy", Peers: []string{classTestPeer}, ReceiveTopics: []string{"app:receive:"},
				SendTopics: []string{"app:"}, Exposure: exposure,
			}}}
			if err := finalizeMeshClasses(&mesh); err != nil {
				t.Fatalf("programmatic finalize: %v", err)
			}
			if err := finalizeMeshClasses(&mesh); err != nil {
				t.Fatalf("second programmatic finalize: %v", err)
			}
			encoded, err := json.Marshal(mesh)
			if err != nil {
				t.Fatal(err)
			}
			var decoded MeshConfig
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			if err := finalizeMeshClasses(&decoded); err != nil {
				t.Fatalf("JSON round-trip finalize: %v", err)
			}
		})
	}
}

func TestMeshClassConfigJSONOmitsEmptyExposure(t *testing.T) {
	encoded, err := json.Marshal(MeshClassConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"Exposure"`) {
		t.Fatalf("JSON renders empty exposure: %s", encoded)
	}
}

func TestMeshClassConfigRejectsDerivedIDCollision(t *testing.T) {
	mesh := &MeshConfig{Classes: []MeshClassConfig{
		{Name: "first", Peers: []string{classTestPeer}, ReceiveTopics: []string{"app:first:"}},
		{Name: "second", Peers: []string{"02f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f9"}, ReceiveTopics: []string{"app:second:"}},
	}}
	err := finalizeMeshClassesWithID(mesh, func(string) uint64 { return 1 })
	if err == nil || !strings.Contains(err.Error(), "mesh.classes[1].name derives the same id") {
		t.Fatalf("error = %v, want derived id collision", err)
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

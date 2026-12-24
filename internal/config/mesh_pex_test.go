package config

import (
	"strings"
	"testing"
)

func TestMeshPeerExchangeDefaultsAndOverrides(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[node]\nname = \"test\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Mesh.PeerExchange || cfg.Mesh.MaxExchangePeers != 8 || cfg.Mesh.AdvertiseURL != "" || cfg.Mesh.MaxPeers != 64 {
		t.Fatalf("unexpected defaults: %+v", cfg.Mesh)
	}
	override, err := Load(writeTestConfig(t, t.TempDir(), `[mesh]
peer_exchange = false
advertise_url = "wss://node.example/mesh"
max_exchange_peers = 0
max_peers = 10
`))
	if err != nil {
		t.Fatal(err)
	}
	if override.Mesh.PeerExchange || override.Mesh.MaxExchangePeers != 0 || override.Mesh.AdvertiseURL != "wss://node.example/mesh" || override.Mesh.MaxPeers != 10 {
		t.Fatalf("overrides not preserved: %+v", override.Mesh)
	}
}

func TestMeshPeerExchangeValidationNamesKey(t *testing.T) {
	tests := []struct {
		body, key string
	}{
		{"[mesh]\nmax_exchange_peers = -1\n", "mesh.max_exchange_peers"},
		{"[mesh]\nmax_exchange_peers = 65\n", "mesh.max_exchange_peers"},
		{"[mesh]\nmax_peers = 0\n", "mesh.max_peers"},
		{"[mesh]\nmax_peers = -1\n", "mesh.max_peers"},
		{"[mesh]\nadvertise_url = \"https://node.example/mesh\"\n", "mesh.advertise_url"},
		{"[mesh]\nadvertise_url = \"ws://user@node.example\"\n", "mesh.advertise_url"},
		{"[mesh]\nadvertise_url = \"ws://node.example?query=1\"\n", "mesh.advertise_url"},
		{"[mesh]\nadvertise_url = \"ws://node.example#fragment\"\n", "mesh.advertise_url"},
		{"[mesh]\nadvertise_url = \"ws://" + strings.Repeat("a", 510) + "\"\n", "mesh.advertise_url"},
	}
	for _, test := range tests {
		_, err := Load(writeTestConfig(t, t.TempDir(), test.body))
		if err == nil || !strings.Contains(err.Error(), test.key) {
			t.Fatalf("body %q: error %v does not name %s", test.body, err, test.key)
		}
	}
}

func TestMeshConnectionLogMaxBytes(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mesh.ConnectionLogMaxBytes != 8388608 {
		t.Fatalf("default = %d, want 8388608", cfg.Mesh.ConnectionLogMaxBytes)
	}
	for _, tc := range []struct {
		value string
		want  int64
	}{{"0", 0}, {"4096", 4096}} {
		cfg, err := Parse([]byte("[mesh]\nconnection_log_max_bytes = " + tc.value + "\n"))
		if err != nil {
			t.Fatalf("%s: %v", tc.value, err)
		}
		if cfg.Mesh.ConnectionLogMaxBytes != tc.want {
			t.Fatalf("%s: got %d", tc.value, cfg.Mesh.ConnectionLogMaxBytes)
		}
	}
	_, err = Parse([]byte("[mesh]\nconnection_log_max_bytes = -1\n"))
	if err == nil || !strings.Contains(err.Error(), "mesh.connection_log_max_bytes must be zero or a positive number") {
		t.Fatalf("negative value must be refused with the mesh key error, got %v", err)
	}
}

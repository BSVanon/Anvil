package config

import (
	"reflect"
	"testing"
)

func TestGatewayMeshURLFormsPreservedWithPlaintextListenerDisabled(t *testing.T) {
	cfg, err := Parse([]byte(`
[node]
listen = ""

[mesh]
seeds = ["wss://peer-a.example/mesh", "ws://peer-b.example:8333"]

[gateway]
enabled = true
api_host = "api.example"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Node.Listen != "" {
		t.Fatalf("node.listen = %q, want explicitly disabled", cfg.Node.Listen)
	}
	want := []string{"wss://peer-a.example/mesh", "ws://peer-b.example:8333"}
	if !reflect.DeepEqual(cfg.Mesh.Seeds, want) {
		t.Fatalf("mesh seeds = %#v, want exact configured forms %#v", cfg.Mesh.Seeds, want)
	}
}

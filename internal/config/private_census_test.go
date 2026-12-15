package config

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestPrivateCensusConfigDefaultAndRegistry(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Mesh.PrivateCensus {
		t.Fatal("mesh.private_census must default true")
	}
	cfg, err = Parse([]byte("[mesh]\nprivate_census = false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mesh.PrivateCensus {
		t.Fatal("mesh.private_census=false was not applied")
	}
	for _, key := range settings.KnownKeys(Config{}) {
		if key.Name == "mesh.private_census" {
			return
		}
	}
	t.Fatal("config-key registry omitted mesh.private_census")
}

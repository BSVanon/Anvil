package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

// Old config files keep working: the legacy section name and the legacy
// secondary-ARC keys produce the same effective config as before.
func TestLegacyMeshAliasStillMapsSeeds(t *testing.T) {
	cfg, err := loadARCConfig(t, "[foundry]\nseeds = [\"wss://peer1.example.com:8333\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Mesh.Seeds, []string{"wss://peer1.example.com:8333"}) {
		t.Fatalf("legacy section did not map to mesh seeds: %v", cfg.Mesh.Seeds)
	}
	cfg, err = loadARCConfig(t, "[mesh]\nseeds = [\"wss://own.example.com\"]\n[foundry]\nseeds = [\"wss://peer1.example.com:8333\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Mesh.Seeds, []string{"wss://own.example.com"}) {
		t.Fatalf("[mesh] seeds must win over the legacy section: %v", cfg.Mesh.Seeds)
	}
}

func TestLegacySecondaryARCKeysStillProduceSameBroadcasters(t *testing.T) {
	cfg, err := loadARCConfig(t, "[arc]\ntaal_enabled=true\ntaal_api_key='k1'\n")
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.ARC.Broadcasters
	if len(got) != 6 {
		t.Fatalf("broadcasters = %+v", got)
	}
	want := BroadcasterConfig{Kind: txrelay.BroadcasterARC, URL: "https://arc.taal.com", APIKey: "k1"}
	if got[0].URL != defaultARCURL || got[1] != want {
		t.Fatalf("secondary ARC entry = %+v, want %+v after primary", got[1], want)
	}

	t.Setenv("ANVIL_TAAL_API_KEY", "env-key")
	p := filepath.Join(t.TempDir(), "anvil.toml")
	if err := os.WriteFile(p, []byte("[arc]\nenabled=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	got = cfg.ARC.Broadcasters
	want = BroadcasterConfig{Kind: txrelay.BroadcasterARC, URL: DefaultSecondaryARCURL, APIKey: "env-key"}
	if len(got) != 6 || got[1] != want || !cfg.ARC.SecondaryEnabled {
		t.Fatalf("env alias broadcasters = %+v", got)
	}
}

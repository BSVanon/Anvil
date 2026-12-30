package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSettingsFixture(t *testing.T, baseExtra, overlay string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "node.toml")
	base := fmt.Sprintf("[node]\ndata_dir = %q\n%s", dir, baseExtra)
	if err := os.WriteFile(path, []byte(base), 0644); err != nil {
		t.Fatal(err)
	}
	if overlay != "" {
		if err := os.WriteFile(filepath.Join(dir, "settings.toml"), []byte(overlay), 0640); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestLoadSettingsOverlayWinsAndReplacesArrays(t *testing.T) {
	path := writeSettingsFixture(t, "\n[content]\nserve = \"off\"\n\n[peers]\nseeds = [\"ws://base\"]\n", "[content]\nserve = \"all\"\n\n[peers]\nseeds = [\"ws://overlay\"]\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Content.Serve != "all" {
		t.Fatalf("content.serve = %q, want overlay value", cfg.Content.Serve)
	}
	if len(cfg.Peers.Seeds) != 1 || cfg.Peers.Seeds[0] != "ws://overlay" {
		t.Fatalf("peers.seeds = %v, want replacement array", cfg.Peers.Seeds)
	}
}

func TestLoadSettingsOverlayReplacesMeshClassesWithSendPolicy(t *testing.T) {
	base := "\n[mesh]\nmax_peers = 64\n[[mesh.classes]]\nname = \"base\"\npeers = [\"" + classTestPeer + "\"]\nreceive_topics = [\"app:base:\"]\n"
	overlay := "[[mesh.classes]]\nname = \"policy\"\npeers = [\"" + classTestPeer + "\"]\nreceive_topics = [\"app:receive:\"]\nsend_topics = [\"app:\"]\nsend_deny_topics = [\"app:private:\"]\nexposure = \"public\"\n"
	cfg, err := Load(writeSettingsFixture(t, base, overlay))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Mesh.Classes) != 1 {
		t.Fatalf("classes = %d, want 1", len(cfg.Mesh.Classes))
	}
	class := cfg.Mesh.Classes[0]
	if class.Name != "policy" || class.Exposure != "public" || len(class.SendTopics) != 1 || class.SendTopics[0] != "app:" || len(class.SendDenyTopics) != 1 || class.SendDenyTopics[0] != "app:private:" {
		t.Fatalf("overlay class = %+v", class)
	}
}

func TestLoadInvalidSettingsOverlayBootsBaseWithNamedWarning(t *testing.T) {
	path := writeSettingsFixture(t, "\n[content]\nserve = \"off\"\n", "[content]\nserve = \"not-a-mode\"\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load should fall back to base: %v", err)
	}
	if cfg.Content.Serve != "off" {
		t.Fatalf("content.serve = %q, want base value", cfg.Content.Serve)
	}
	warnings := strings.Join(cfg.Warnings, "\n")
	if !strings.Contains(warnings, "ignored invalid settings.toml") || !strings.Contains(warnings, "content.serve") {
		t.Fatalf("warnings = %q, want ignored overlay and bad key", warnings)
	}
}

func TestLoadStrictOverlayRefusesUnreadableAndKeepsInvalidFallback(t *testing.T) {
	t.Run("unreadable", func(t *testing.T) {
		path := writeSettingsFixture(t, "", "[net]\nproxy_mode = \"all\"\n")
		_, err := LoadStrictOverlayWithReader(path, func(overlayPath string) ([]byte, error) {
			return nil, os.ErrPermission
		})
		if err == nil || !strings.Contains(err.Error(), "settings overlay") {
			t.Fatalf("error = %v, want unreadable settings overlay", err)
		}
	})

	t.Run("invalid remains a warned base config", func(t *testing.T) {
		path := writeSettingsFixture(t, "\n[content]\nserve = \"off\"\n", "[content]\nserve = \"not-a-mode\"\n")
		cfg, err := LoadStrictOverlay(path)
		if err != nil {
			t.Fatalf("LoadStrictOverlay should fall back to base: %v", err)
		}
		if cfg.Content.Serve != "off" || !strings.Contains(strings.Join(cfg.Warnings, "\n"), "ignored invalid settings.toml") {
			t.Fatalf("config = %+v, want warned base config", cfg)
		}
	})
}

func TestLoadSyntacticallyBrokenOverlayNamesCanonicalKey(t *testing.T) {
	path := writeSettingsFixture(t, "\n[content]\nserve = \"off\"\n", "[content]\nserve = [\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load should fall back to base: %v", err)
	}
	if got := strings.Join(cfg.Warnings, "\n"); !strings.Contains(got, "content.serve") {
		t.Fatalf("warning does not name bad key: %q", got)
	}
}

func TestLoadOverlayFinalizationFailureFallsBackToBase(t *testing.T) {
	t.Setenv("ANVIL_TAAL_API_KEY", "test-key")
	overlay := "[arc]\nbroadcasters = [{kind = \"arc\", url = \"https://relay.example.invalid\"}]\n"
	path := writeSettingsFixture(t, "", overlay)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load should fall back after finalization: %v", err)
	}
	if !cfg.ARC.SecondaryEnabled {
		t.Fatal("base config did not receive the environment override after fallback")
	}
	if got := strings.Join(cfg.Warnings, "\n"); !strings.Contains(got, "arc.broadcasters") {
		t.Fatalf("warning does not name overlay key: %q", got)
	}
}

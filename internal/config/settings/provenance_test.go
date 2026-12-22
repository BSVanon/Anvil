package settings_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

func newStoreAt(basePath string) *settings.Store {
	return settings.NewStore(basePath, config.Config{}, func(data []byte) (any, error) { return config.Parse(data) })
}

func sourceOf(t *testing.T, store *settings.Store, key string) settings.Source {
	t.Helper()
	entry, err := store.Get(key)
	if err != nil {
		t.Fatalf("Get %s: %v", key, err)
	}
	return entry.Source
}

// A key the decoder reads is credited to the layer that wrote it whatever its
// casing, and a quoted dotted key, which the decoder does not read as the
// nested setting, is credited to no layer.
func TestShowCreditsEverySpellingTheDecoderReads(t *testing.T) {
	for name, tc := range map[string]struct {
		base, overlay string
		want          settings.Source
	}{
		"canonical base":          {"[mesh]\nunlisted = true\n", "", settings.SourceBase},
		"table casing in base":    {"[Mesh]\nunlisted = true\n", "", settings.SourceBase},
		"key casing in base":      {"[mesh]\nUnlisted = true\n", "", settings.SourceBase},
		"upper case in base":      {"[MESH]\nUNLISTED = true\n", "", settings.SourceBase},
		"quoted parts in base":    {"[\"mesh\"]\n\"unlisted\" = true\n", "", settings.SourceBase},
		"canonical overlay":       {"", "[mesh]\nunlisted = true\n", settings.SourceOverlay},
		"literal dotted base":     {"\"mesh.unlisted\" = true\n", "", settings.SourceDefault},
		"literal dotted overlay":  {"", "\"mesh.unlisted\" = true\n", settings.SourceDefault},
		"literal over real base":  {"[mesh]\nunlisted = true\n", "\"mesh.unlisted\" = false\n", settings.SourceBase},
		"literal over real value": {"", "\"mesh.unlisted\" = false\n[mesh]\nunlisted = true\n", settings.SourceOverlay},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			basePath := filepath.Join(dir, "node.toml")
			// Root-level keys come first so they stay at the root.
			body := tc.base + "[node]\ndata_dir = \"" + dir + "\"\n"
			if err := os.WriteFile(basePath, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.overlay != "" {
				if err := os.WriteFile(filepath.Join(dir, settings.OverlayFileName), []byte(tc.overlay), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			store := newStoreAt(basePath)
			if got := sourceOf(t, store, "mesh.unlisted"); got != tc.want {
				t.Fatalf("mesh.unlisted source = %s, want %s", got, tc.want)
			}
		})
	}
}

// A quoted dotted overlay key that names a root-only setting is refused as
// root-only, as the nested spelling is; an unknown one is refused as unknown.
func TestOverlayRefusesAQuotedDottedRootOnlyKey(t *testing.T) {
	for name, tc := range map[string]struct{ overlay, want string }{
		"nested":         {"[node]\ndata_dir = \"/x\"\n", "root-only"},
		"quoted dotted":  {"\"node.data_dir\" = \"/x\"\n", "root-only"},
		"quoted unknown": {"\"node.nonsense\" = \"/x\"\n", "unknown config key"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := settings.MergeText([]byte("[node]\ndata_dir = \"/base\"\n"), []byte(tc.overlay), config.Config{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("MergeText error = %v, want %q", err, tc.want)
			}
		})
	}
	// Read as a base file the same key is credited to nothing and not refused.
	if _, err := settings.MergeText([]byte("\"node.data_dir\" = \"/x\"\n"), nil, config.Config{}); err != nil {
		t.Fatalf("base with a quoted dotted key: %v", err)
	}
}

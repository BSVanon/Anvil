package settings_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

func newStore(t *testing.T, extra string) (*settings.Store, string, string) {
	t.Helper()
	dir := t.TempDir()
	basePath := filepath.Join(dir, "node.toml")
	base := fmt.Sprintf("[node]\ndata_dir = %q\n\n[peers]\nseeds = [\"ws://base\"]\n%s", dir, extra)
	if err := os.WriteFile(basePath, []byte(base), 0644); err != nil {
		t.Fatal(err)
	}
	store := settings.NewStore(basePath, config.Config{}, func(data []byte) (any, error) {
		return config.Parse(data)
	})
	return store, basePath, dir
}

func TestOverlayPrecedenceArrayReplacementAndSources(t *testing.T) {
	store, basePath, dir := newStore(t, "[content]\nserve = \"all\"\n")
	if _, err := store.Set("peers.seeds", `["ws://overlay"]`, settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set("capabilities.custom", `[{type="archive", enabled=true}]`, settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Peers.Seeds) != 1 || cfg.Peers.Seeds[0] != "ws://overlay" {
		t.Fatalf("effective seeds = %v, want replacement array", cfg.Peers.Seeds)
	}
	if len(cfg.Capabilities.Custom) != 1 || cfg.Capabilities.Custom[0]["type"] != "archive" {
		t.Fatalf("inline-table array = %#v", cfg.Capabilities.Custom)
	}
	entry, err := store.Get("peers.seeds")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Source != settings.SourceOverlay {
		t.Fatalf("source = %q, want overlay", entry.Source)
	}
	baseEntry, err := store.Get("content.serve")
	if err != nil || baseEntry.Source != settings.SourceBase {
		t.Fatalf("base source = %q, %v", baseEntry.Source, err)
	}
	defaultEntry, err := store.Get("node.name")
	if err != nil || defaultEntry.Source != settings.SourceDefault {
		t.Fatalf("default source = %q, %v", defaultEntry.Source, err)
	}
	info, err := os.Stat(filepath.Join(dir, settings.OverlayFileName))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0640 {
		t.Fatalf("overlay mode = %o, want 0640", got)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	fileStat, fileOK := info.Sys().(*syscall.Stat_t)
	dirStat, dirOK := dirInfo.Sys().(*syscall.Stat_t)
	if !fileOK || !dirOK || fileStat.Uid != dirStat.Uid || fileStat.Gid != dirStat.Gid {
		t.Fatalf("overlay owner does not match data directory owner")
	}
}

func TestOverlayRejectsRootOnlyTypoAndInvalidValueBeforeWrite(t *testing.T) {
	store, _, dir := newStore(t, "")
	tests := []struct {
		name string
		set  string
		want string
	}{
		{"root-only", "node.data_dir=/tmp/elsewhere", "root-only"},
		{"typo", "content.sevre=all", "unknown config key"},
		{"invalid value", "content.serve=bogus", "merged config is invalid"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := store.SetAssignment(test.set, settings.OverlayLayer)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			if _, statErr := os.Stat(filepath.Join(dir, settings.OverlayFileName)); !os.IsNotExist(statErr) {
				t.Fatalf("overlay was written after rejection: %v", statErr)
			}
		})
	}
}

func TestBaseRefusesShadowedKeyUntilOverlayUnset(t *testing.T) {
	store, _, _ := newStore(t, "[content]\nserve = \"all\"\n")
	if _, err := store.Set("content.serve", "off", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	_, err := store.Set("content.serve", "scoped", settings.BaseLayer)
	if err == nil || !strings.Contains(err.Error(), "set in the overlay; unset it there first") {
		t.Fatalf("shadow error = %v", err)
	}
	if _, err := store.Unset("content.serve", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set("content.serve", "scoped", settings.BaseLayer); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidUpdateLeavesExistingOverlayByteIdentical(t *testing.T) {
	store, _, dir := newStore(t, "")
	if _, err := store.Set("content.serve", "off", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, settings.OverlayFileName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set("content.serve", "not-a-mode", settings.OverlayLayer); err == nil {
		t.Fatal("invalid update succeeded")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("invalid update changed overlay\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestShowRedactsEverySecretTableEntry(t *testing.T) {
	extra := `[identity]
wif = "secret-wif"

[api]
auth_token = "secret-token"
tls_key = "secret-tls-key"

[arc]
api_key = "secret-api-key"
taal_api_key = "secret-taal-key"
`
	store, _, _ := newStore(t, extra)
	entries, err := store.Show()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-wif", "secret-token", "secret-tls-key", "secret-api-key", "secret-taal-key"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("show leaked %q: %s", secret, encoded)
		}
	}
	if got := strings.Count(string(encoded), `"\u003cset\u003e"`); got < 5 {
		t.Fatalf("show redacted %d populated secrets, want at least 5: %s", got, encoded)
	}
}

func TestOverlayReceiveOnlyMeshClassOmitsExposureAndReloadsPrivate(t *testing.T) {
	store, basePath, dir := newStore(t, "")
	assignment := `mesh.classes=[{name="receive", peers=["0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66"], receive_topics=["app:"]}]`
	if _, err := store.SetAssignment(assignment, settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	overlay, err := os.ReadFile(filepath.Join(dir, settings.OverlayFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(overlay), "exposure") {
		t.Fatalf("overlay renders omitted exposure: %s", overlay)
	}
	cfg, err := config.Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Mesh.Classes[0].Exposure; got != "private" {
		t.Fatalf("reloaded exposure = %q, want private", got)
	}
}

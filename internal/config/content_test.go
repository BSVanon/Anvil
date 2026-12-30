package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadContentDefaults(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[node]\nname = \"test\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Content
	if len(c.TrackOrigins) != 0 || c.MaxTrackedOrigins != 1000 || c.MaxWatchedOutpoints != 10000 ||
		c.SpendPollInterval != 600 || c.TipPendingTimeout != 86400 {
		t.Fatalf("defaults = %+v", c)
	}
	if c.TxFolder != "" {
		t.Fatalf("expected tx_folder off by default, got %q", c.TxFolder)
	}
	if c.TxFolderMaxBytes != 100_000_000 {
		t.Fatalf("expected default tx_folder_max_bytes=100000000, got %d", c.TxFolderMaxBytes)
	}
	if c.TxFolderMinFreeBytes != 1_073_741_824 {
		t.Fatalf("expected default tx_folder_min_free_bytes=1073741824, got %d", c.TxFolderMinFreeBytes)
	}
	if c.CacheMaxBytes != 268_435_456 {
		t.Fatalf("expected default cache_max_bytes=268435456, got %d", c.CacheMaxBytes)
	}
}

// TestLoadContentTxFolderMustBeAbsolute: a relative tx_folder is a config
// error naming the field.
func TestLoadContentTxFolderMustBeAbsolute(t *testing.T) {
	_, err := Load(writeTestConfig(t, t.TempDir(), "[content]\ntx_folder = \"relative/path\"\n"))
	if err == nil || !strings.Contains(err.Error(), "tx_folder") {
		t.Fatalf("expected a tx_folder error, got %v", err)
	}
}

// TestLoadContentTxFolderExplicitValues: an absolute path and a custom
// cap load without error and round-trip exactly.
func TestLoadContentTxFolderExplicitValues(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, "txs")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(writeTestConfig(t, dir, "[content]\ntx_folder = \""+folder+"\"\ntx_folder_max_bytes = 5000\ntx_folder_min_free_bytes = 1234\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Content.TxFolder != folder {
		t.Fatalf("got tx_folder=%q, want %q", cfg.Content.TxFolder, folder)
	}
	if cfg.Content.TxFolderMaxBytes != 5000 {
		t.Fatalf("got tx_folder_max_bytes=%d, want 5000", cfg.Content.TxFolderMaxBytes)
	}
	if cfg.Content.TxFolderMinFreeBytes != 1234 {
		t.Fatalf("got tx_folder_min_free_bytes=%d, want 1234", cfg.Content.TxFolderMinFreeBytes)
	}
}

// TestLoadContentTxFolderMissingDirWarnsAndDoesNotFail: Load must succeed
// when tx_folder names a directory that does not exist yet, recording one
// warning naming the setting.
func TestLoadContentTxFolderMissingDirWarnsAndDoesNotFail(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "does-not-exist-yet")
	cfg, err := Load(writeTestConfig(t, dir, "[content]\ntx_folder = \""+missing+"\"\n"))
	if err != nil {
		t.Fatalf("a missing tx_folder must not fail Load, got: %v", err)
	}
	if cfg.Content.TxFolder != missing {
		t.Fatalf("got tx_folder=%q, want %q", cfg.Content.TxFolder, missing)
	}
	if got := strings.Join(cfg.Warnings, "\n"); strings.Contains(got, missing) || !strings.Contains(got, "content.tx_folder does not exist") {
		t.Fatalf("expected a missing-folder diagnosis without the path, got %q", got)
	}
}

func TestLoadContentMissingTxFolderWarningDependsOnDataDir(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	for _, test := range []struct {
		name   string
		folder string
		warn   bool
	}{
		{name: "inside", folder: dataDir + "/./tx"},
		{name: "dot-dot-prefixed child", folder: filepath.Join(dataDir, "..x")},
		{name: "dot-dot-prefixed sibling", folder: filepath.Join(dir, "..x"), warn: true},
		{name: "outside", folder: filepath.Join(dir, "elsewhere", "tx"), warn: true},
		{name: "shared prefix", folder: dataDir + "-x/tx", warn: true},
		{name: "parent traversal", folder: dataDir + "/../tx", warn: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := fmt.Sprintf("[node]\ndata_dir = %q\n[content]\ntx_folder = %q\n", dataDir+"/.", test.folder)
			cfg, err := Load(writeTestConfig(t, dir, body))
			if err != nil {
				t.Fatal(err)
			}
			if !test.warn {
				for _, warning := range cfg.Warnings {
					if strings.HasPrefix(warning, "content.tx_folder ") {
						t.Errorf("unexpected tx_folder warning %q", warning)
					}
				}
				return
			}
			want := "content.tx_folder does not exist yet; reads will miss until it is created"
			if !slices.Contains(cfg.Warnings, want) {
				t.Errorf("warnings = %q, want %q", cfg.Warnings, want)
			}
		})
	}
}

func TestLoadContentTxFolderRegularFileWarns(t *testing.T) {
	dir := t.TempDir()
	notDir := filepath.Join(dir, "transactions.txt")
	if err := os.WriteFile(notDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(writeTestConfig(t, dir, "[content]\ntx_folder = \""+notDir+"\"\n"))
	if err != nil {
		t.Fatalf("a non-directory tx_folder must warn without failing startup: %v", err)
	}
	if cfg.Content.TxFolder != notDir {
		t.Fatalf("tx_folder = %q, want %q", cfg.Content.TxFolder, notDir)
	}
	if got := strings.Join(cfg.Warnings, "\n"); strings.Contains(got, notDir) || !strings.Contains(got, "is not a directory") {
		t.Fatalf("warnings = %q, want directory diagnosis without the path", got)
	}
}

func TestLoadContentTxFolderInaccessibleWarns(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "private")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(parent, "transactions")
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	cfg, err := Load(writeTestConfig(t, dir, "[content]\ntx_folder = \""+folder+"\"\n"))
	if err != nil {
		t.Fatalf("an inaccessible tx_folder must warn without failing startup: %v", err)
	}
	if got := strings.Join(cfg.Warnings, "\n"); strings.Contains(got, folder) || !strings.Contains(got, "cannot be inspected (error_class=permission)") {
		t.Fatalf("warnings = %q, want inaccessible-folder diagnosis", got)
	}
}

func TestLoadContentExplicitValues(t *testing.T) {
	upper := strings.Repeat("AB", 32)
	cfg, err := Load(writeTestConfig(t, t.TempDir(), `
[content]
track_origins = ["`+upper+`.2", " `+strings.Repeat("0", 64)+`_0 "]
max_tracked_origins = 5
max_watched_outpoints = 50
spend_poll_interval = 120
tip_pending_timeout = 3600
cache_max_bytes = 123456
`))
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Content
	want := []string{strings.ToLower(upper) + "_2", strings.Repeat("0", 64) + "_0"}
	if len(c.TrackOrigins) != 2 || c.TrackOrigins[0] != want[0] || c.TrackOrigins[1] != want[1] {
		t.Fatalf("track_origins = %q, want %q", c.TrackOrigins, want)
	}
	if c.MaxTrackedOrigins != 5 || c.MaxWatchedOutpoints != 50 || c.SpendPollInterval != 120 || c.TipPendingTimeout != 3600 || c.CacheMaxBytes != 123456 {
		t.Fatalf("values = %+v", c)
	}
}

func TestLoadContentRefusesABadOrigin(t *testing.T) {
	for _, bad := range []string{"", "abc_0", strings.Repeat("0", 64), strings.Repeat("0", 64) + "_x", strings.Repeat("g", 64) + "_0"} {
		_, err := Load(writeTestConfig(t, t.TempDir(), "[content]\ntrack_origins = [\""+bad+"\"]\n"))
		if err == nil || !strings.Contains(err.Error(), "track_origins") {
			t.Fatalf("%q: err %v", bad, err)
		}
	}
}

func TestLoadContentNegativeValuesFailClosed(t *testing.T) {
	for key, body := range map[string]string{
		"max_tracked_origins":      "[content]\nmax_tracked_origins = -1\n",
		"spend_poll_interval":      "[content]\nspend_poll_interval = -5\n",
		"tx_folder_min_free_bytes": "[content]\ntx_folder_min_free_bytes = -1\n",
		"cache_max_bytes":          "[content]\ncache_max_bytes = -1\n",
	} {
		if _, err := Load(writeTestConfig(t, t.TempDir(), body)); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("%s: error = %v", key, err)
		}
	}
}

func TestLoadContentCacheMaxBytesZeroDisablesCaching(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[content]\ncache_max_bytes = 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Content.CacheMaxBytes != 0 {
		t.Fatalf("cache_max_bytes = %d, want 0", cfg.Content.CacheMaxBytes)
	}
}

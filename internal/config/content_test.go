package config

import (
	"log"
	"os"
	"path/filepath"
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
	cfg, err := Load(writeTestConfig(t, dir, "[content]\ntx_folder = \""+folder+"\"\ntx_folder_max_bytes = 5000\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Content.TxFolder != folder {
		t.Fatalf("got tx_folder=%q, want %q", cfg.Content.TxFolder, folder)
	}
	if cfg.Content.TxFolderMaxBytes != 5000 {
		t.Fatalf("got tx_folder_max_bytes=%d, want 5000", cfg.Content.TxFolderMaxBytes)
	}
}

// TestLoadContentTxFolderMissingDirLogsOneWarningAndDoesNotFail: Load must
// succeed (not fail startup) when tx_folder names a directory that does
// not exist yet, logging exactly one warning naming it.
func TestLoadContentTxFolderMissingDirLogsOneWarningAndDoesNotFail(t *testing.T) {
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	dir := t.TempDir()
	missing := filepath.Join(dir, "does-not-exist-yet")
	cfg, err := Load(writeTestConfig(t, dir, "[content]\ntx_folder = \""+missing+"\"\n"))
	if err != nil {
		t.Fatalf("a missing tx_folder must not fail Load, got: %v", err)
	}
	if cfg.Content.TxFolder != missing {
		t.Fatalf("got tx_folder=%q, want %q", cfg.Content.TxFolder, missing)
	}
	if !strings.Contains(logged.String(), missing) {
		t.Fatalf("expected a warning naming %q, got log:\n%s", missing, logged.String())
	}
}

func TestLoadContentTxFolderRegularFileWarns(t *testing.T) {
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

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
	if got := logged.String(); !strings.Contains(got, notDir) || !strings.Contains(got, "is not a directory") {
		t.Fatalf("warning = %q, want path and directory diagnosis", got)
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
`))
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Content
	want := []string{strings.ToLower(upper) + "_2", strings.Repeat("0", 64) + "_0"}
	if len(c.TrackOrigins) != 2 || c.TrackOrigins[0] != want[0] || c.TrackOrigins[1] != want[1] {
		t.Fatalf("track_origins = %q, want %q", c.TrackOrigins, want)
	}
	if c.MaxTrackedOrigins != 5 || c.MaxWatchedOutpoints != 50 || c.SpendPollInterval != 120 || c.TipPendingTimeout != 3600 {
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
		"max_tracked_origins": "[content]\nmax_tracked_origins = -1\n",
		"spend_poll_interval": "[content]\nspend_poll_interval = -5\n",
	} {
		if _, err := Load(writeTestConfig(t, t.TempDir(), body)); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("%s: error = %v", key, err)
		}
	}
}

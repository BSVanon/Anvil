package config

import (
	"os"
	"strings"
	"testing"
)

func TestGASPSyncBackoffMaxDefaultAndBounds(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Overlay.GASPSyncBackoffMaxSecs != 86400 {
		t.Fatalf("default overlay.gasp_sync_backoff_max_secs = %d, want 86400", cfg.Overlay.GASPSyncBackoffMaxSecs)
	}
	for _, bad := range []string{"0", "59", "604801"} {
		if _, err := Parse([]byte("[overlay]\ngasp_sync_backoff_max_secs = " + bad + "\n")); err == nil ||
			!strings.Contains(err.Error(), "overlay.gasp_sync_backoff_max_secs") {
			t.Errorf("gasp_sync_backoff_max_secs = %s: err = %v, want a range error naming the key", bad, err)
		}
	}
	for _, good := range []string{"60", "3600", "604800"} {
		cfg, err := Parse([]byte("[overlay]\ngasp_sync_backoff_max_secs = " + good + "\n"))
		if err != nil {
			t.Errorf("gasp_sync_backoff_max_secs = %s: %v", good, err)
			continue
		}
		if got := cfg.Overlay.GASPSyncBackoffMaxSecs; got <= 0 {
			t.Errorf("gasp_sync_backoff_max_secs = %s parsed as %d", good, got)
		}
	}
}

func TestGASPSyncBackoffMaxIsDocumented(t *testing.T) {
	for _, path := range []string{"../../docs/operator/settings.md", "../../anvil.example.toml"} {
		doc, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(doc), "gasp_sync_backoff_max_secs") {
			t.Errorf("%s omits overlay.gasp_sync_backoff_max_secs", path)
		}
	}
}

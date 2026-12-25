package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

// The CLI report shows the overlay.uhrp_legacy row the node's operator report
// carries: its status, its count (decoded from JSON as a float) and the
// plain-words summary a positive count earns.
func TestReportJSONShowsTheUHRPLegacyRowWithItsCount(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "anvil.toml")
	if err := os.WriteFile(configPath, []byte(fmt.Sprintf("[node]\ndata_dir = %q\n", dir)), 0o600); err != nil {
		t.Fatal(err)
	}
	original := doctorReportAdminGet
	doctorReportAdminGet = func(string, string) map[string]interface{} {
		return map[string]interface{}{"results": []interface{}{
			map[string]interface{}{"id": doctor.UHRPLegacyID, "status": "ok", "fields": map[string]interface{}{"legacy_submits": 7.0}},
		}}
	}
	t.Cleanup(func() { doctorReportAdminGet = original })
	out := captureStdout(t, func() { cmdDoctor([]string{"--config", configPath, "--report-json"}) })
	var report struct {
		Results []doctor.Result `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("report-json is not JSON: %v\n%s", err, out)
	}
	for _, row := range report.Results {
		if row.ID != doctor.UHRPLegacyID {
			continue
		}
		if row.Status != doctor.StatusOK || row.Fields["legacy_submits"] != 7.0 || row.Summary != doctor.UHRPLegacySummary {
			t.Fatalf("overlay.uhrp_legacy row = %#v, want ok, count 7 and the legacy summary", row)
		}
		return
	}
	t.Fatalf("the report-json output has no overlay.uhrp_legacy row:\n%s", out)
}

// The admin wiring hands the doctor the real legacy-submit count, so the row a
// node reports moves with the submits it admits, and it is absent (nil) while
// the overlay is off.
func TestAdminConfigPassesTheRealUHRPLegacyCount(t *testing.T) {
	cfg := &config.Config{}
	cfg.Node.DataDir = t.TempDir()
	off := (&nodeRuntime{cfg: cfg}).adminConfig()
	if off.UHRPLegacySubmits != nil {
		t.Fatal("the legacy-submit count is wired while the overlay is off")
	}
	on := (&nodeRuntime{cfg: cfg, v3Eng: &engine.Engine{}}).adminConfig()
	if on.UHRPLegacySubmits == nil {
		t.Fatal("the admin wiring dropped the legacy-submit count: the doctor row would read skipped")
	}
	before := on.UHRPLegacySubmits()
	topics.CountUHRPLegacySubmit()
	if got := on.UHRPLegacySubmits() - before; got != 1 {
		t.Fatalf("the wired count rose by %d after one counted submit, want 1", got)
	}
}

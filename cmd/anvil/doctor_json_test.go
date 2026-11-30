package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestDoctorJSONReportsInvalidOverlayAndUsesBaseConfig(t *testing.T) {
	root := t.TempDir()
	configPath := writeGatewayTestConfig(t, root, "api.invalid", "")
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.Node.DataDir, 0750); err != nil {
		t.Fatal(err)
	}
	overlayPath := filepath.Join(cfg.Node.DataDir, settings.OverlayFileName)
	if err := os.WriteFile(overlayPath, []byte("[api]\noperator_keys = [\n"), 0640); err != nil {
		t.Fatal(err)
	}

	output := captureStdout(t, func() {
		cmdDoctor([]string{"--config", configPath, "--no-fix", "--json"})
	})
	var report struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(output), &report); err != nil {
		t.Fatalf("decode doctor JSON %q: %v", output, err)
	}
	if warnings := strings.Join(report.Warnings, "\n"); !strings.Contains(warnings, "ignored invalid settings.toml") || !strings.Contains(warnings, "parse settings overlay") {
		t.Fatalf("doctor warnings = %q, want overlay parse finding", warnings)
	}
}

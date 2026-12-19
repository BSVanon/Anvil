package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

func configCLIBase(t *testing.T, extra string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "node.toml")
	text := fmt.Sprintf("[node]\ndata_dir = %q\n%s", dir, extra)
	if err := os.WriteFile(path, []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigCLISetAndShowSourcesWithRedaction(t *testing.T) {
	path := configCLIBase(t, "\n[api]\nauth_token = \"do-not-print\"\n")
	setOutput := captureStdout(t, func() {
		cmdConfig([]string{"set", "-config", path, "content.serve=off"})
	})
	if !strings.Contains(setOutput, `"applies": "restart"`) {
		t.Fatalf("set output = %q, want applies restart", setOutput)
	}

	showOutput := captureStdout(t, func() {
		cmdConfig([]string{"show", "-config", path})
	})
	if strings.Contains(showOutput, "do-not-print") || !strings.Contains(showOutput, `"<set>"`) {
		t.Fatalf("show redaction failed: %s", showOutput)
	}
	var entries []settings.Entry
	if err := json.Unmarshal([]byte(showOutput), &entries); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if entry.Key == "content.serve" {
			found = entry.Source == settings.SourceOverlay && entry.Value == "off"
		}
	}
	if !found {
		t.Fatalf("content.serve overlay entry missing from show: %s", showOutput)
	}
}

func TestConfigCLISetGoodNeighbourRefusalPercent(t *testing.T) {
	path := configCLIBase(t, "")
	output := captureStdout(t, func() {
		cmdConfig([]string{"set", "-config", path, "good_neighbour.refusal_alert_percent=65"})
	})
	if !strings.Contains(output, `"key": "good_neighbour.refusal_alert_percent"`) {
		t.Fatalf("set output=%q", output)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GoodNeighbour.RefusalAlertPercent != 65 {
		t.Fatalf("effective refusal percentage=%d", cfg.GoodNeighbour.RefusalAlertPercent)
	}
}

func TestConfigCLISetTollQuoteTTL(t *testing.T) {
	path := configCLIBase(t, "")
	output := captureStdout(t, func() {
		cmdConfig([]string{"set", "-config", path, "capbox.toll_quote_ttl_seconds=120"})
	})
	if !strings.Contains(output, `"key": "capbox.toll_quote_ttl_seconds"`) {
		t.Fatalf("set output=%q", output)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.Capbox.TollQuoteTTLSeconds != 120 {
		t.Fatalf("effective toll quote TTL=%d err=%v", cfg.Capbox.TollQuoteTTLSeconds, err)
	}
}

func TestConfigShowMasksMonitorURLAfterHost(t *testing.T) {
	path := configCLIBase(t, "\n[monitor]\nping_url = \"https://url-user-sentinel@example.test/path-sentinel?query-sentinel=yes\"\n")
	output := captureStdout(t, func() { cmdConfig([]string{"show", "-config", path}) })
	if !strings.Contains(output, "\"https://example.test/…\"") {
		t.Fatalf("monitor URL masking missing: %s", output)
	}
	for _, secret := range []string{"url-user-sentinel", "path-sentinel", "query-sentinel"} {
		if strings.Contains(output, secret) {
			t.Fatalf("config show leaked monitor URL component %q: %s", secret, output)
		}
	}
}

func TestInvalidOverlayWarningIsVisibleToDoctor(t *testing.T) {
	path := configCLIBase(t, "\n[content]\nserve = \"off\"\n")
	dir := filepath.Dir(path)
	if err := os.WriteFile(filepath.Join(dir, settings.OverlayFileName), []byte("[content]\nserve = \"bad\"\n"), 0640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { doctorConfigWarnings(cfg) })
	if !strings.Contains(out, "content.serve") || !strings.Contains(out, "settings.toml") {
		t.Fatalf("doctor did not show overlay warning: %q", out)
	}
}

func TestConfigBaseRootErrorsNameConfigCommand(t *testing.T) {
	for _, command := range []string{"anvil config set --base", "anvil config unset --base"} {
		err := requireRoot(command, 1)
		want := command + " requires root (use sudo)"
		if err == nil || err.Error() != want {
			t.Fatalf("requireRoot(%q) = %v, want %q", command, err, want)
		}
	}
	if err := requireRoot("anvil deploy", 1); err == nil || err.Error() != "anvil deploy requires root (use sudo)" {
		t.Fatalf("deploy root error changed: %v", err)
	}
}

func TestConfigCLISetMeshClosed(t *testing.T) {
	path := configCLIBase(t, "")
	out := captureStdout(t, func() { cmdConfig([]string{"set", "-config", path, "mesh.closed=true"}) })
	if !strings.Contains(out, `"applies": "restart"`) {
		t.Fatalf("set output = %q, want applies restart", out)
	}
	cfg, err := config.Load(path)
	if err != nil || !cfg.Mesh.Closed {
		t.Fatalf("reload did not enable mesh.closed: cfg=%v, err=%v", cfg, err)
	}
}

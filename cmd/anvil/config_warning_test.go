package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

func writeWarningConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "anvil.toml")
	if err := os.WriteFile(path, []byte("[content]\nserv = \"off\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func recordedWarningConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("[content]\nserv = \"off\"\n[messaging]\nttl_seconds = 50\nforward_copy_ttl = 100\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 2 {
		t.Fatalf("warnings = %v, want two recorded warnings", cfg.Warnings)
	}
	return cfg
}

func TestInfoAndTokenDoNotPrintConfigWarnings(t *testing.T) {
	wif, _ := testIdentityKey(t)
	t.Setenv("ANVIL_IDENTITY_WIF", wif)
	path := writeWarningConfig(t)
	for name, run := range map[string]func([]string){"info": cmdInfo, "token": cmdToken} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(old) })
			out := captureStdout(t, func() { run([]string{"-config", path}) })
			if strings.Contains(out, "content.serv") || strings.Contains(logs.String(), "content.serv") {
				t.Fatalf("config warning reached %s output: stdout=%q logs=%q", name, out, logs.String())
			}
		})
	}
}

func TestLogConfigWarningsOnce(t *testing.T) {
	cfg := recordedWarningConfig(t)
	counts := make(map[string]int)
	old := configWarningLogf
	configWarningLogf = func(format string, args ...any) { counts[fmt.Sprintf(format, args...)]++ }
	t.Cleanup(func() { configWarningLogf = old })
	logConfigWarnings(cfg)
	for _, warning := range cfg.Warnings {
		if got := counts["WARNING: "+warning]; got != 1 {
			t.Fatalf("%q logged %d times, want once", warning, got)
		}
	}
}

func TestWatchSettingsOverlayRefusalInStartupWarning(t *testing.T) {
	const rejected = "9223372036854775808"
	const privateLine = "private-sentinel"
	dir := t.TempDir()
	path := filepath.Join(dir, "anvil.toml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("[node]\ndata_dir = %q\n", dir)), 0o600); err != nil {
		t.Fatal(err)
	}
	overlay := filepath.Join(dir, settings.OverlayFileName)
	value := "[\"\"\"\n" + privateLine + " = part of a value\n\"\"\", " + rejected + "]"
	if err := os.WriteFile(overlay, []byte("[ops]\nwatch_doh = "+value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	old := configWarningLogf
	configWarningLogf = func(format string, args ...any) { fmt.Fprintf(&logs, format+"\n", args...) }
	t.Cleanup(func() { configWarningLogf = old })
	logConfigWarnings(cfg)
	want := "WARNING: settings: ignored invalid " + settings.OverlayFileName +
		": parse settings overlay: ops.watch_doh has an invalid TOML value\n"
	if got := logs.String(); got != want {
		t.Fatalf("startup warning = %q, want %q", got, want)
	}
}

func TestDoctorConfigWarningsAreAdvisories(t *testing.T) {
	cfg := recordedWarningConfig(t)
	out := captureStdout(t, func() { doctorConfigWarnings(cfg) })
	for _, warning := range cfg.Warnings {
		if got := strings.Count(out, warning); got != 1 {
			t.Fatalf("%q rendered %d times, want once: %q", warning, got, out)
		}
	}
	if !strings.Contains(out, "⚠") {
		t.Fatalf("warnings were not rendered as advisories: %q", out)
	}
}

func TestDoctorShowsUnhostedPublishedTopicWarning(t *testing.T) {
	dir := t.TempDir()
	raw := []byte("[node]\ndata_dir = \"" + dir + "\"\npublic_url = \"https://node.invalid\"\n[overlay]\nbuiltin_topics = []\npublish_topics = [\"tm_later\"]\n")
	cfg, err := config.LoadBytes(raw, filepath.Join(dir, "anvil.toml"))
	if err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { doctorConfigWarnings(cfg) })
	if !strings.Contains(out, "overlay.publish_topics") || !strings.Contains(out, "tm_later") {
		t.Fatalf("doctor output lacks unhosted published-topic warning: %q", out)
	}
}

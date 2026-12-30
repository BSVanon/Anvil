package config

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

func TestParseUsesDaemonValidationWithoutEnvironment(t *testing.T) {
	t.Setenv("ANVIL_IDENTITY_WIF", "environment-secret")
	cfg, err := Parse([]byte("[node]\nmode=\"standard\"\n[api]\nrate_limit=7\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API.RateLimit != 7 {
		t.Fatalf("rate_limit = %d", cfg.API.RateLimit)
	}
	if cfg.Identity.WIF != "" || cfg.API.AuthToken != "" {
		t.Fatal("Parse read environment or derived a token")
	}
	if _, err := Parse([]byte("[api]\nrate_limit=\"bad\"\n")); err == nil {
		t.Fatal("Parse accepted daemon-invalid TOML")
	}
}

func TestParseRecordsWarningsWithoutPrinting(t *testing.T) {
	var printed bytes.Buffer
	old := log.Writer()
	log.SetOutput(&printed)
	t.Cleanup(func() { log.SetOutput(old) })
	cfg, err := Parse([]byte("[content]\nserv = \"off\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Warnings, "\n"); !strings.Contains(got, "at TOML entries [2]") || strings.Contains(got, "content.serv") {
		t.Fatalf("warnings = %q", got)
	}
	if got := printed.String(); got != "" {
		t.Fatalf("Parse printed %q", got)
	}
}

func TestConfigWarningsKeepFirstOccurrence(t *testing.T) {
	cfg := &Config{}
	cfg.addWarning("first")
	cfg.addWarning("second")
	cfg.addWarning("first")
	if got, want := strings.Join(cfg.Warnings, ","), "first,second"; got != want {
		t.Fatalf("warnings = %q, want %q", got, want)
	}
}

package config

import (
	"strings"
	"testing"
)

func TestContentIsolatedHostValidation(t *testing.T) {
	valid := []string{"content.example", "content.0257a145.nodes.example", "a-b.example", isolatedHostOfLength(189)}
	for _, host := range valid {
		cfg, err := Parse([]byte("[content]\nisolated_host = \"" + host + "\"\n"))
		if err != nil || cfg.Content.IsolatedHost != host {
			t.Fatalf("valid host %q: config=%v error=%v", host, cfg, err)
		}
	}
	invalid := []string{
		"https://content.example", "content.example:443", "content.example/path",
		"Content.example", "content_example", ".content.example", "content.example.",
		"-content.example", "content-.example", "127.0.0.1", strings.Repeat("a", 64) + ".example", isolatedHostOfLength(190),
	}
	for _, host := range invalid {
		if _, err := Parse([]byte("[content]\nisolated_host = \"" + host + "\"\n")); err == nil || !strings.Contains(err.Error(), "content.isolated_host") {
			t.Fatalf("invalid host %q error = %v", host, err)
		}
	}
}

func isolatedHostOfLength(length int) string {
	return strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", length-128)
}

func TestContentIsolatedHostDefaultsOff(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Content.IsolatedHost != "" {
		t.Fatalf("isolated_host = %q, want empty", cfg.Content.IsolatedHost)
	}
}

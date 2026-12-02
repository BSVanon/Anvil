package config

import (
	"strings"
	"testing"
)

func TestNamedPeersWithoutAllowedPeersRecordsWarning(t *testing.T) {
	cfg := &Config{}
	cfg.Overlay.NamedPeers = []string{" ", "https://peer.invalid"}
	warnNamedPeersWithoutMembers(cfg)
	joined := strings.Join(cfg.Warnings, "\n")
	if !strings.Contains(joined, "named peers cannot receive protected outputs") {
		t.Fatalf("warnings = %q", joined)
	}

	cfg = &Config{}
	cfg.Overlay.NamedPeers = []string{"https://peer.invalid"}
	cfg.Mesh.AllowedPeers = []string{"02" + strings.Repeat("11", 32)}
	warnNamedPeersWithoutMembers(cfg)
	if len(cfg.Warnings) != 0 {
		t.Fatalf("configured members warnings = %q", cfg.Warnings)
	}
}

func TestInvalidAllowedPeerCurvePointIsAWarningNotAValidationError(t *testing.T) {
	invalid := "02" + strings.Repeat("ff", 32)
	cfg, err := Parse([]byte("[mesh]\nallowed_peers = [\"" + invalid + "\"]\n"))
	if err != nil {
		t.Fatalf("compressed-key-shaped legacy value stopped boot: %v", err)
	}
	warnings := strings.Join(cfg.Warnings, "\n")
	if !strings.Contains(warnings, "mesh.allowed_peers") || !strings.Contains(warnings, "curve") {
		t.Fatalf("warnings = %q, want invalid curve-point warning", warnings)
	}
}

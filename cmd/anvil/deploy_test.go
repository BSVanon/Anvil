package main

import (
	"errors"
	"strings"
	"testing"
)

func TestRecursiveOwnershipFailureIsReported(t *testing.T) {
	err := chownRecursiveWithRunner("/data", "daemon", func(string, ...string) error {
		return errors.New("injected")
	})
	if err == nil || err.Error() != "set data directory ownership" {
		t.Fatalf("err=%v", err)
	}
}

func TestStatusURLForListenPreservesHostAndMapsWildcards(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{"0.0.0.0:9333", "http://127.0.0.1:9333/status"},
		{"[::]:9444", "http://127.0.0.1:9444/status"},
		{"127.0.0.2:9555", "http://127.0.0.2:9555/status"},
		{"[2606:4700:4700::2]:9666", "http://[2606:4700:4700::2]:9666/status"},
	}
	for _, tt := range tests {
		got, err := statusURLForListen(tt.input)
		if err != nil || got != tt.want {
			t.Errorf("statusURLForListen(%q) = %q, %v; want %q", tt.input, got, err, tt.want)
		}
	}
}

func TestRenderConfigWithoutPublicURLDoesNotInventOne(t *testing.T) {
	rendered := renderConfig("a", "/var/lib/anvil", "", "node", "", "/etc/anvil")
	if strings.Contains(rendered, "public_url =") {
		t.Fatalf("deploy invented a public URL:\n%s", rendered)
	}
}

func TestRenderUnitUsesControlGroupStop(t *testing.T) {
	unit := renderUnit("a", "/etc/anvil", "/var/lib/anvil", "/opt/anvil")
	if !strings.Contains(unit, "KillMode=control-group") {
		t.Fatal("expected KillMode=control-group in generated unit")
	}
	if !strings.Contains(unit, "TimeoutStopSec=30") {
		t.Fatal("expected TimeoutStopSec=30 in generated unit")
	}
}

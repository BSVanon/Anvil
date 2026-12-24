package main

import (
	"strings"
	"testing"
)

func TestConfigSetAcceptsUHRPLegacyAdmit(t *testing.T) {
	path := configCLIBase(t, "")
	out := captureStdout(t, func() {
		cmdConfig([]string{"set", "-config", path, "overlay.uhrp_legacy_admit=false"})
	})
	if !strings.Contains(out, `"applies": "restart"`) {
		t.Fatalf("config set output = %q", out)
	}
}

package main

import (
	"strings"
	"testing"
)

func TestConfigSetAcceptsTopicQuotaWarningPercent(t *testing.T) {
	path := configCLIBase(t, "")
	out := captureStdout(t, func() {
		cmdConfig([]string{"set", "-config", path, "overlay.topic_quota_warn_percent=80"})
	})
	if !strings.Contains(out, `"applies": "restart"`) {
		t.Fatalf("config set output = %q", out)
	}
}

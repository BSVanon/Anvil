package main

import (
	"strings"
	"testing"
	"time"
)

func TestDoctorCommandHeaderSectionAllowsSlowTipAfterRecentSync(t *testing.T) {
	now := time.Now().UTC()
	headers := map[string]interface{}{
		"height":        float64(100),
		"tip_time":      now.Add(-40 * time.Minute).Format(time.RFC3339),
		"sync_lag_secs": float64(2400),
		"sync": map[string]interface{}{
			"last_success_at": now.Add(-time.Minute).Format(time.RFC3339),
			"last_tip":        float64(100),
		},
	}
	output := captureStdout(t, func() { doctorHeaderStatus(headers) })
	if !strings.Contains(output, "✓ header sync lag: 2400s") || strings.Contains(output, "⚠ header sync lag") {
		t.Fatalf("doctor header output=%q", output)
	}
}

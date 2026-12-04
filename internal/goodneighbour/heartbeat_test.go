package goodneighbour

import (
	"testing"
	"time"
)

func TestHeadersHealthyAllowsSlowBlockWithRecentSync(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	if !HeadersHealthy(now.Add(-time.Minute), true, now.Add(-40*time.Minute), now, 10*time.Minute) {
		t.Fatal("recent successful sync with a slow block is healthy")
	}
	if HeadersHealthy(now.Add(-11*time.Minute), true, now, now, 10*time.Minute) {
		t.Fatal("stale sync is unhealthy")
	}
}

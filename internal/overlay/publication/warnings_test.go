package publication

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPendingOlderThanCountsOnlyJournalTrackersStillDue(t *testing.T) {
	dir := t.TempDir()
	firstSeen := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(dir, JournalFileName)
	write := func(delivered bool) {
		t.Helper()
		body := fmt.Sprintf(`{"version":2,"entries":[{"first_seen":%q,"trackers":[{"delivered":%t}]}]}`, firstSeen.Format(time.RFC3339), delivered)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(false)
	for _, tc := range []struct {
		elapsed time.Duration
		want    int
	}{
		{time.Minute, 0}, {2 * time.Hour, 1}, {Expiry + time.Hour, 1},
	} {
		count, err := PendingOlderThan(dir, WarningAge, firstSeen.Add(tc.elapsed))
		if err != nil || count != tc.want {
			t.Fatalf("count at %v = %d, %v; want %d", tc.elapsed, count, err, tc.want)
		}
	}
	write(true)
	if count, err := PendingOlderThan(dir, WarningAge, firstSeen.Add(Expiry)); err != nil || count != 0 {
		t.Fatalf("completed delivery counted: %d, %v", count, err)
	}
}

package goodneighbour

import (
	"testing"
	"time"
)

func TestLimitsTripAtThresholdAndResume(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	l := newLimiter(Limits{AdvertMintsPerDay: 2, SendsPerHostPerMinute: 2}, func() time.Time { return now })
	for _, allowed := range []bool{true, true, false} {
		if got := l.AllowAdvert(); got != allowed {
			t.Fatalf("advert allowed = %v, want %v", got, allowed)
		}
	}
	for _, allowed := range []bool{true, true, false} {
		if got := l.AllowSend("peer"); got != allowed {
			t.Fatalf("send allowed = %v, want %v", got, allowed)
		}
	}
	if !l.Tripped() {
		t.Fatal("expected a tripped limit")
	}
	now = now.Add(time.Minute)
	if !l.AllowSend("peer") {
		t.Fatal("send did not resume in next window")
	}
}

func TestHostStateIsBounded(t *testing.T) {
	l := NewLimiter(Limits{})
	for i := 0; i < MaxHosts+10; i++ {
		l.AllowSend(string(rune('a' + i)))
	}
	if l.HostCount() != MaxHosts {
		t.Fatalf("host state = %d, want %d including other", l.HostCount(), MaxHosts)
	}
}

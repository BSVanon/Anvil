package goodneighbour

import (
	"testing"
	"time"
)

func TestRefusalAlertNeedsTwentyRefusalsAndExpiresAfterAnHour(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	state := newState(Limits{SendsPerHostPerMinute: 100, RefusalAlertPercent: 50}, nil, func() time.Time { return now })
	for i := 0; i < 19; i++ {
		state.AllowOverlaySend("peer.example", false)
		state.RecordOverlayRefusal("peer.example")
	}
	if snapshot := state.Snapshot(); snapshot.RefusalAlert {
		t.Fatalf("nineteen sends raised an alert: %+v", snapshot.Hosts)
	}
	state.AllowOverlaySend("peer.example", false)
	if snapshot := state.Snapshot(); snapshot.RefusalAlert {
		t.Fatalf("nineteen refusals out of twenty sends raised an alert: %+v", snapshot.Hosts)
	}
	state.RecordOverlayRefusal("peer.example")
	if snapshot := state.Snapshot(); !snapshot.RefusalAlert || !snapshot.Hosts[0].RefusalAlert {
		t.Fatalf("twenty refusals did not alert: %+v", snapshot.Hosts)
	}

	now = now.Add(61 * time.Minute)
	if snapshot := state.Snapshot(); snapshot.RefusalAlert || snapshot.Hosts[0].SendsLastHour != 0 {
		t.Fatalf("expired traffic still alerts: %+v", snapshot.Hosts)
	}
}

func TestRefusalAlertPercentageAndOffSetting(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name     string
		percent  int
		refusals int
		want     bool
	}{
		{name: "below threshold", percent: 50, refusals: 19},
		{name: "at threshold", percent: 50, refusals: 20, want: true},
		{name: "disabled", percent: 0, refusals: 20},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := newState(Limits{SendsPerHostPerMinute: 100, RefusalAlertPercent: test.percent}, nil, func() time.Time { return now })
			for i := 0; i < 40; i++ {
				state.AllowOverlaySend("peer.example", false)
				if i < test.refusals {
					state.RecordOverlayRefusal("peer.example")
				}
			}
			if got := state.Snapshot().RefusalAlert; got != test.want {
				t.Fatalf("alert = %t, want %t", got, test.want)
			}
		})
	}
}

func TestBoundedOtherRowNeverRaisesRefusalAlert(t *testing.T) {
	state := NewState(Limits{RefusalAlertPercent: 50}, nil)
	for i := 0; i < MaxHosts-1; i++ {
		state.AllowOverlaySend(string(rune('a'+i)), true)
	}
	for i := 0; i < 20; i++ {
		state.AllowOverlaySend("overflow.example", true)
		state.RecordOverlayRefusal("overflow.example")
	}
	snapshot := state.Snapshot()
	if snapshot.RefusalAlert {
		t.Fatalf("other row raised aggregate alert: %+v", snapshot.Hosts)
	}
	for _, host := range snapshot.Hosts {
		if host.Host == otherHost && host.RefusalAlert {
			t.Fatalf("other row alert = %+v", host)
		}
	}
}

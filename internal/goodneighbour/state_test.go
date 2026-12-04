package goodneighbour

import (
	"testing"
	"time"
)

func TestStateBoundsHostsAndTripsOutboundLimit(t *testing.T) {
	s := NewState(Limits{SendsPerHostPerMinute: 1}, nil)
	if !s.AllowSend("first.example", false) || s.AllowSend("first.example", false) {
		t.Fatal("first host limit was not enforced")
	}
	for n := 0; n < MaxHosts+10; n++ {
		s.Refusal(string(rune('a'+n)) + ".example")
	}
	got := s.Snapshot()
	if !got.LimitTripped || len(got.Hosts) > MaxHosts {
		t.Fatalf("snapshot = %#v", got)
	}
}

func TestGASPPullsAreCountedWithoutTrippingSendLimit(t *testing.T) {
	s := NewState(Limits{SendsPerHostPerMinute: 1}, nil)
	if !s.AllowSend("peer.example", true) || !s.AllowSend("peer.example", true) {
		t.Fatal("GASP pull was refused")
	}
	got := s.Snapshot()
	if got.LimitTripped || len(got.Hosts) != 1 || got.Hosts[0].GASPSyncRequests != 2 {
		t.Fatalf("GASP snapshot = %#v", got)
	}
	if !s.AllowSend("peer.example", false) || s.AllowSend("peer.example", false) || !s.Tripped() {
		t.Fatal("push limit was not enforced independently of GASP pulls")
	}
}

func TestAdvertReservationRollsBackAndTripExpires(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s := newState(Limits{AdvertMintsPerDay: 2}, nil, func() time.Time { return now })
	if !s.ReserveAdverts(2) {
		t.Fatal("initial advert reservation failed")
	}
	s.RollbackAdverts(2)
	if !s.ReserveAdverts(2) {
		t.Fatal("rolled-back capacity was not restored")
	}
	if s.ReserveAdverts(1) || !s.AdvertLimitTripped() {
		t.Fatal("daily advert limit did not trip")
	}
	now = now.Add(24 * time.Hour)
	if s.AdvertLimitTripped() {
		t.Fatal("daily advert trip did not expire")
	}
}

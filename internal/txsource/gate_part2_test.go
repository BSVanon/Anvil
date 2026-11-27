package txsource

import (
	"testing"
	"time"
)

func TestGateDefault429HoldIsSixtySeconds(t *testing.T) {
	g := newGate(0, 0)
	before := time.Now()
	g.rateLimited(0)
	ok, until, capped, cooldown := g.try(before)
	if ok || capped || !cooldown {
		t.Fatalf("try = ok %v capped %v cooldown %v", ok, capped, cooldown)
	}
	hold := until.Sub(before)
	if hold < 60*time.Second || hold > 60*time.Second+time.Second {
		t.Fatalf("default 429 hold = %v, want 60 seconds", hold)
	}
}

func TestGateDailyCapResetsAtUTCDay(t *testing.T) {
	g := newGate(0, 1)
	// Use explicit UTC instants around midnight; local timezone must not
	// influence the key.
	dayOne := time.Date(2026, 11, 27, 23, 59, 59, 0, time.UTC)
	if ok, _, _, _ := g.try(dayOne); !ok {
		t.Fatal("first request of the UTC day was refused")
	}
	if ok, _, capped, _ := g.try(dayOne.Add(500 * time.Millisecond)); ok || !capped {
		t.Fatalf("second request = ok %v capped %v, want capped", ok, capped)
	}
	if ok, _, _, _ := g.try(dayOne.Add(2 * time.Second)); !ok {
		t.Fatal("first request after UTC midnight was not allowed")
	}
}

func TestBitailsGateIsWiredToOneThousandPerDay(t *testing.T) {
	g := gateFor(Bitails)
	if g.dailyCap != 1000 {
		t.Fatalf("Bitails daily cap = %d, want 1000", g.dailyCap)
	}
}

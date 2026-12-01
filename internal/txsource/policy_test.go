package txsource

import (
	"testing"
	"time"
)

func TestSourcePolicyReachesGateAndHTTPClient(t *testing.T) {
	p, err := NewProvidersWithPolicies([]string{WhatsOnChain}, URLOverrides{}, nil, Policies{WhatsOnChain: {RatePerSec: 2, Burst: 7, RequestTimeout: time.Second, CooldownMin: 2 * time.Second, CooldownMax: 3 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	c := p.clients[0]
	if c.http.Timeout != time.Second || c.gate.gap != time.Second/2 || c.gate.burst != 7 || c.gate.cooldownMin != 2*time.Second || c.gate.cooldownMax != 3*time.Second {
		t.Fatalf("policy not installed: %#v", c.gate)
	}
}

func TestBurstGateAllowsBurstThenPacesAndCountsDailyCap(t *testing.T) {
	g := newBurstGate(10, 3, 10, time.Minute, time.Hour)
	now := time.Now()
	for i := 0; i < 3; i++ {
		if ok, _, _, _ := g.try(now); !ok {
			t.Fatalf("call %d in burst was refused", i+1)
		}
	}
	ok, until, capped, cooldown := g.try(now)
	if ok || capped || cooldown || !until.After(now) {
		t.Fatalf("fourth call = ok:%v until:%v capped:%v cooldown:%v", ok, until, capped, cooldown)
	}
	if ok, _, _, _ = g.try(until.Add(time.Nanosecond)); !ok {
		t.Fatal("fourth call was not admitted after one token")
	}
	if g.dayCount != 4 {
		t.Fatalf("daily cap count = %d, want 4", g.dayCount)
	}
}

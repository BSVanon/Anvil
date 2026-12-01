package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func TestResolverLookupCachedNeverStartsDNS(t *testing.T) {
	origin := testOutpoint(94, 0)
	fake := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	clock := time.Now()
	r := newTestResolver(fake, &clock)
	if got, ok := r.LookupCached(context.Background(), "site.example"); ok || got != "" {
		t.Fatalf("empty cache = %q %v", got, ok)
	}
	if calls := fake.callCount(); calls != 0 {
		t.Fatalf("cache-only miss made %d DNS calls", calls)
	}
	if got, ok := r.Lookup(context.Background(), "site.example", false); !ok || got != origin {
		t.Fatalf("populate cache = %q %v", got, ok)
	}
	if got, ok := r.LookupCached(context.Background(), "site.example"); !ok || got != origin {
		t.Fatalf("cache hit = %q %v", got, ok)
	}
	if calls := fake.callCount(); calls != 1 {
		t.Fatalf("cache-only hit made DNS calls: %d", calls)
	}
}

func TestPinPolicyReloadUsesLastAppliedOrCachedTXT(t *testing.T) {
	origin := testOutpoint(98, 0)
	fake := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	p, allow, resolver := newTestPolicy(t, "domain site.example pin-seq 0\n", fake)
	pins := p.PinPolicyFor(context.Background(), allow.Snapshot(), nil)
	if len(pins) != 0 || fake.callCount() != 0 {
		t.Fatalf("cold reload = pins %#v, DNS calls %d", pins, fake.callCount())
	}
	if got, ok := resolver.Lookup(context.Background(), "site.example", false); !ok || got != origin {
		t.Fatalf("populate cache = %q %v", got, ok)
	}
	pins = p.PinPolicyFor(context.Background(), allow.Snapshot(), nil)
	if pins[origin] != (sitesfile.Pin{Kind: "pin-seq", Sequence: 0}) || fake.callCount() != 1 {
		t.Fatalf("warm reload = pins %#v, DNS calls %d", pins, fake.callCount())
	}
	pins = p.PinPolicyFor(context.Background(), allow.Snapshot(), map[string]string{"site.example": origin})
	if pins[origin] != (sitesfile.Pin{Kind: "pin-seq", Sequence: 0}) || fake.callCount() != 1 {
		t.Fatalf("last-applied reload = pins %#v, DNS calls %d", pins, fake.callCount())
	}
}

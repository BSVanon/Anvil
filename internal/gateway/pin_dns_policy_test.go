package gateway

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestExpiredUnpinnedDomainReloadKeepsScopeAndLatest(t *testing.T) {
	f := newVersionedFixture()
	f.v.pending[f.v2] = false
	fake := &fakeTXTLookup{records: []string{"ordfs=" + f.origin}}
	p, allow, resolver := newTestPolicy(t, "domain site.example.org\n", fake)
	clock := time.Now()
	resolver.now = func() time.Time { return clock }
	origins, pins, domains := p.PinnedTrackedOriginsFor(context.Background(), allow.Snapshot(), 10)
	if len(origins) != 1 || origins[0] != f.origin || domains["site.example.org"] != f.origin {
		t.Fatalf("live policy = origins %v, domains %#v", origins, domains)
	}

	x, _ := newTestIndex(t, f.g, f.v, nil)
	x.SetOrigins(origins)
	x.SetPins(pins)
	x.round(context.Background())
	if !x.Has(f.v2) {
		t.Fatal("fixture did not publish the domain's latest version")
	}
	clock = clock.Add(6 * time.Minute)
	calls := fake.callCount()
	reloadPins := p.PinPolicyFor(context.Background(), allow.Snapshot(), domains)
	x.SetPins(reloadPins)
	if fake.callCount() != calls || !x.Has(f.v2) {
		t.Fatalf("reload made %d DNS calls and latest scope published=%v", fake.callCount()-calls, x.Has(f.v2))
	}

	view := NewPinnedVersionView(f.v)
	view.SetPins(reloadPins)
	if got, err := view.Latest(f.origin); err != nil || got != f.v2 {
		t.Fatalf("node latest = %q, %v", got, err)
	}
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: f.g, Versions: f.v, ContentScope: "site"})
	if got := getSite(sh, "/"); got.Code != http.StatusOK || got.Header().Get(outpointHeader) != f.v2 {
		t.Fatalf("site root = %d outpoint %q", got.Code, got.Header().Get(outpointHeader))
	}
	if got := getSite(sh, "/content/"+f.origin+"?seq=-1"); got.Code != http.StatusOK || got.Header().Get(outpointHeader) != f.v2 {
		t.Fatalf("site latest = %d outpoint %q", got.Code, got.Header().Get(outpointHeader))
	}
}

func TestPinnedDomainNegativeAnswersLeaveOtherOriginsUntouched(t *testing.T) {
	healthy, latest := testOutpoint(101, 0), testOutpoint(102, 0)
	moving, movingLatest := testOutpoint(121, 0), testOutpoint(122, 0)
	v := &trackedVersions{
		versions: map[string][]string{healthy: {healthy, latest}, moving: {moving, movingLatest}},
		pending:  map[string]bool{}, immutable: map[string]bool{},
	}
	view := NewPinnedVersionView(v)
	x, _ := newTestIndex(t, newIndexContent(), v, nil)
	fake := &fakeTXTLookup{records: []string{"ordfs=" + moving}}
	p, allow, resolver := newTestPolicy(t, "origin "+healthy+"\ndomain absent.example pin-seq 0\n", fake)
	clock := time.Now()
	resolver.now = func() time.Time { return clock }
	origins, pins, domains := p.PinnedTrackedOriginsFor(context.Background(), allow.Snapshot(), 10)
	if len(origins) != 2 || domains["absent.example"] != moving || pins[moving].Kind != "pin-seq" {
		t.Fatalf("initial positive policy = origins %v, domains %#v, pins %#v", origins, domains, pins)
	}
	view.SetPins(pins)
	x.SetPins(pins)
	x.SetOrigins(origins)
	x.round(context.Background())
	if !x.Has(latest) {
		t.Fatal("fixture did not publish the unrelated origin's scope")
	}
	healthyEntry := x.entries[healthy]
	if healthyEntry == nil {
		t.Fatal("fixture did not retain the unrelated origin entry")
	}
	healthyHeld := healthyEntry.held

	check := func(answer string) {
		t.Helper()
		origins, pins, domains := p.PinnedTrackedOriginsFor(context.Background(), allow.Snapshot(), 10)
		if len(origins) != 1 || origins[0] != healthy || len(pins) != 0 {
			t.Fatalf("%s policy = origins %v, pins %#v", answer, origins, pins)
		}
		if origin, seen := domains["absent.example"]; !seen || origin != "" {
			t.Fatalf("%s domain mapping = %q, seen %v", answer, origin, seen)
		}
		view.SetPins(pins)
		x.SetPins(pins)
		if x.entries[healthy] != healthyEntry || healthyEntry.held != healthyHeld || x.stored != healthyHeld {
			t.Fatalf("%s changed the unrelated entry or its accounting: entry=%p held=%d stored=%d", answer, x.entries[healthy], healthyEntry.held, x.stored)
		}
		if !x.Has(latest) {
			t.Fatalf("%s withdrew the unrelated origin before the rebuild", answer)
		}
		x.SetOrigins(origins)
		x.round(context.Background())
		if got, err := view.Latest(healthy); err != nil || got != latest {
			t.Fatalf("%s healthy latest = %q, %v", answer, got, err)
		}
		if !x.Has(latest) {
			t.Fatalf("%s withdrew the healthy origin's scope", answer)
		}
	}

	clock = clock.Add(6 * time.Minute)
	fake.records = nil
	fake.err = &net.DNSError{IsNotFound: true}
	check("NXDOMAIN")
	clock = clock.Add(2 * time.Minute)
	fake.err = nil
	fake.records = []string{"unrelated=value"}
	check("NOERROR without a valid record")
}

func TestPinnedDomainStaleGracePinsOnlyTheServedOrigin(t *testing.T) {
	stale, staleLatest := testOutpoint(103, 0), testOutpoint(104, 0)
	other, otherLatest := testOutpoint(105, 0), testOutpoint(106, 0)
	v := &trackedVersions{
		versions: map[string][]string{stale: {stale, staleLatest}, other: {other, otherLatest}},
		pending:  map[string]bool{}, immutable: map[string]bool{},
	}
	fake := &fakeTXTLookup{records: []string{"ordfs=" + stale}}
	p, allow, resolver := newTestPolicy(t, "origin "+stale+"\norigin "+other+"\ndomain flaky.example pin-seq 0\n", fake)
	clock := time.Now()
	resolver.now = func() time.Time { return clock }
	if _, _, domains := p.PinnedTrackedOriginsFor(context.Background(), allow.Snapshot(), 10); domains["flaky.example"] != stale {
		t.Fatalf("initial domain mapping = %#v", domains)
	}

	clock = clock.Add(6 * time.Minute)
	fake.err = &net.DNSError{IsTimeout: true}
	origins, pins, domains := p.PinnedTrackedOriginsFor(context.Background(), allow.Snapshot(), 10)
	if domains["flaky.example"] != stale || pins[stale].Sequence != 0 || len(pins) != 1 {
		t.Fatalf("stale policy = domains %#v, pins %#v", domains, pins)
	}
	if got, pin, ok := p.AllowedWithPin(context.Background(), "flaky.example"); !ok || got != stale || pin != pins[stale] {
		t.Fatalf("served domain = %q, pin %#v, allowed %v", got, pin, ok)
	}

	view := NewPinnedVersionView(v)
	view.SetPins(pins)
	if got, err := view.Latest(stale); err != nil || got != stale {
		t.Fatalf("stale origin pin = %q, %v", got, err)
	}
	if got, err := view.Latest(other); err != nil || got != otherLatest {
		t.Fatalf("unrelated origin latest = %q, %v", got, err)
	}
	x, _ := newTestIndex(t, newIndexContent(), v, nil)
	x.SetPins(pins)
	x.SetOrigins(origins)
	x.round(context.Background())
	if x.Has(staleLatest) || !x.Has(otherLatest) {
		t.Fatalf("stale pin touched the wrong scope: stale-latest=%v other-latest=%v", x.Has(staleLatest), x.Has(otherLatest))
	}
}

func TestPinnedDomainDNSMoveTransfersPin(t *testing.T) {
	oldOrigin, oldLatest := testOutpoint(107, 0), testOutpoint(108, 0)
	newOrigin, newLatest := testOutpoint(109, 0), testOutpoint(110, 0)
	v := &trackedVersions{
		versions: map[string][]string{oldOrigin: {oldOrigin, oldLatest}, newOrigin: {newOrigin, newLatest}},
		pending:  map[string]bool{}, immutable: map[string]bool{},
	}
	fake := &fakeTXTLookup{records: []string{"ordfs=" + oldOrigin}}
	p, allow, resolver := newTestPolicy(t, "origin "+oldOrigin+"\norigin "+newOrigin+"\ndomain moving.example pin-seq 0\n", fake)
	clock := time.Now()
	resolver.now = func() time.Time { return clock }
	_, firstPins, firstDomains := p.PinnedTrackedOriginsFor(context.Background(), allow.Snapshot(), 10)
	if firstDomains["moving.example"] != oldOrigin || firstPins[oldOrigin].Kind != "pin-seq" {
		t.Fatalf("initial policy = domains %#v, pins %#v", firstDomains, firstPins)
	}

	clock = clock.Add(6 * time.Minute)
	fake.records = []string{"ordfs=" + newOrigin}
	_, movedPins, movedDomains := p.PinnedTrackedOriginsFor(context.Background(), allow.Snapshot(), 10)
	if movedDomains["moving.example"] != newOrigin || movedPins[newOrigin].Kind != "pin-seq" {
		t.Fatalf("moved policy = domains %#v, pins %#v", movedDomains, movedPins)
	}
	if _, pinned := movedPins[oldOrigin]; pinned {
		t.Fatalf("old origin retained the domain pin: %#v", movedPins)
	}
	view := NewPinnedVersionView(v)
	view.SetPins(movedPins)
	if got, err := view.Latest(oldOrigin); err != nil || got != oldLatest {
		t.Fatalf("old origin latest after move = %q, %v", got, err)
	}
	if got, err := view.Latest(newOrigin); err != nil || got != newOrigin {
		t.Fatalf("new origin pin after move = %q, %v", got, err)
	}
}

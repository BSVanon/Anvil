package gateway

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func TestParseSitesFilePinsAreStrict(t *testing.T) {
	origin := testOutpoint(71, 0)
	valid := []string{
		"domain site.example pin-seq 0\n",
		"domain site.example pin-outpoint " + origin + "\n",
		"origin " + origin + " pin-seq 1\n",
		"origin " + origin + " pin-outpoint " + origin + "\n",
		"domain site.example\norigin " + origin + "\n",
	}
	for _, text := range valid {
		if _, err := parseSitesFile([]byte(text)); err != nil {
			t.Fatalf("valid sites file %q: %v", text, err)
		}
	}
	invalid := []string{
		"domain site.example pin-seq -1\n",
		"domain site.example pin-seq nope\n",
		"domain site.example pin-outpoint nope\n",
		"domain site.example pin-seq 1 extra\n",
		"domain site.example pin-seq 1 pin-outpoint " + origin + "\n",
	}
	for _, text := range invalid {
		if _, err := parseSitesFile([]byte(text)); errclass.Reason(err) != "ERR_GATEWAY_SITE_INVALID" {
			t.Fatalf("invalid sites file %q: %v", text, err)
		}
	}
}

func TestParseSitesFileKeepsExistingFormsGolden(t *testing.T) {
	origin := testOutpoint(70, 0)
	owner := "02" + "1111111111111111111111111111111111111111111111111111111111111111"
	snap, err := parseSitesFile([]byte("# gateway sites\n\ndomain Existing.Example.\norigin " + origin + "\ndomain registered.example # registered-by " + owner + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !snap.HasDomain("existing.example") || !snap.HasDomain("registered.example") || !snap.HasOrigin(origin) {
		t.Fatalf("existing forms changed: %#v", snap)
	}
}

func TestPinnedVersionsFailsClosedAndOutpointSurvivesRenumbering(t *testing.T) {
	origin, first, pinned := testOutpoint(80, 0), testOutpoint(81, 0), testOutpoint(82, 0)
	v := &trackedVersions{versions: map[string][]string{origin: {origin, first, pinned}}, pending: map[string]bool{}, immutable: map[string]bool{}}
	p := NewPinnedVersions(v, origin, sitesfile.Pin{Kind: "pin-outpoint", Outpoint: pinned})
	if got, err := p.Latest(origin); err != nil || got != pinned {
		t.Fatalf("outpoint pin = %q, %v", got, err)
	}
	// The selector remains the outpoint, not an index: a changed index still
	// resolves the same tracked location.
	v.versions[origin] = []string{origin, pinned}
	if got, err := p.Latest(origin); err != nil || got != pinned {
		t.Fatalf("renumbered outpoint pin = %q, %v", got, err)
	}
	p.Pin.Outpoint = testOutpoint(83, 0)
	if _, err := p.Latest(origin); err != ErrPinnedUnavailable {
		t.Fatalf("unknown pin error = %v", err)
	}
}

func TestPinnedVersionViewAppliesCurrentPinFromEveryLocator(t *testing.T) {
	origin, first, latest := testOutpoint(84, 0), testOutpoint(85, 0), testOutpoint(86, 0)
	v := &trackedVersions{versions: map[string][]string{origin: {origin, first, latest}}, pending: map[string]bool{}, immutable: map[string]bool{}}
	view := NewPinnedVersionView(v)
	view.SetPins(map[string]sitesfile.Pin{origin: {Kind: "pin-seq", Sequence: 0}})
	if got, err := view.ResolveVersionAt(first, -1); err != nil || got.Outpoint != origin {
		t.Fatalf("latest from a later locator = %#v, %v", got, err)
	}
	if got, err := view.ResolveVersionAt(origin, 2); err != nil || got.Outpoint != latest {
		t.Fatalf("explicit history = %#v, %v", got, err)
	}
}

func TestOverlayUnpinClearsRootSelectorWithoutRemovingSite(t *testing.T) {
	root, err := parseSitesFile([]byte("domain site.example pin-seq 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	overlay, err := parseSitesFile([]byte("domain site.example\n"))
	if err != nil {
		t.Fatal(err)
	}
	merged := mergeSnapshots(root, overlay, &Snapshot{domains: map[string]struct{}{}, origins: map[string]struct{}{}})
	if !merged.HasDomain("site.example") || merged.DomainPin("site.example").Kind != "" {
		t.Fatalf("overlay clear = allowed %v pin %#v", merged.HasDomain("site.example"), merged.DomainPin("site.example"))
	}
}

func TestPinnedSiteServesPinAndRefusesNewerScope(t *testing.T) {
	f := newVersionedFixture()
	f.v.pending[f.v2] = false
	fake := &fakeTXTLookup{records: []string{"ordfs=" + f.origin}}
	p, _, _ := newTestPolicy(t, "domain site.example.org pin-seq 0\n", fake)
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: f.g, Versions: f.v, ContentScope: "site"})
	if got := getSite(sh, "/"); got.Code != http.StatusOK || got.Header().Get(outpointHeader) != f.origin {
		t.Fatalf("root = %d outpoint %q", got.Code, got.Header().Get(outpointHeader))
	}
	if got := getSite(sh, "/content/"+f.origin+"?seq=-1"); got.Code != http.StatusOK || got.Header().Get(outpointHeader) != f.origin {
		t.Fatalf("seq=-1 = %d outpoint %q body %q", got.Code, got.Header().Get(outpointHeader), got.Body.String())
	}
	if got := getSite(sh, "/content/"+f.origin+"?seq=1"); got.Code != http.StatusOK || got.Header().Get(outpointHeader) != f.v1 {
		t.Fatalf("explicit seq = %d outpoint %q", got.Code, got.Header().Get(outpointHeader))
	}
	if got := getSite(sh, "/content/"+f.v1Asset); got.Code != http.StatusNotFound {
		t.Fatalf("newer scoped asset = %d", got.Code)
	}
}

func TestPinnedSiteUnavailableIs503(t *testing.T) {
	f := newVersionedFixture()
	fake := &fakeTXTLookup{records: []string{"ordfs=" + f.origin}}
	p, _, _ := newTestPolicy(t, "domain site.example.org pin-seq 2\n", fake)
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: f.g, Versions: f.v, ContentScope: "site"})
	if got := getSite(sh, "/"); got.Code != http.StatusServiceUnavailable || got.Body.String() != "pinned version unavailable\n" {
		t.Fatalf("pending pin = %d %q", got.Code, got.Body.String())
	}
}

func TestReorgedAwayPinsReturn503(t *testing.T) {
	f := newVersionedFixture()
	f.v.pending[f.v2] = false
	fake := &fakeTXTLookup{records: []string{"ordfs=" + f.origin}}
	for name, pin := range map[string]string{
		"outpoint": "pin-outpoint " + f.v1,
		"sequence": "pin-seq 1",
	} {
		t.Run(name, func(t *testing.T) {
			p, _, _ := newTestPolicy(t, "domain site.example.org "+pin+"\n", fake)
			sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: f.g, Versions: f.v, ContentScope: "site"})
			if got := getSite(sh, "/"); got.Code != http.StatusOK || got.Header().Get(outpointHeader) != f.v1 {
				t.Fatalf("before reorg = %d %q", got.Code, got.Header().Get(outpointHeader))
			}
			f.v.versions[f.origin] = []string{f.origin}
			if got := getSite(sh, "/"); got.Code != http.StatusServiceUnavailable || got.Body.String() != "pinned version unavailable\n" {
				t.Fatalf("after reorg = %d %q", got.Code, got.Body.String())
			}
		})
		f.v.versions[f.origin] = []string{f.origin, f.v1, f.v2}
	}
}

func TestTXTRecordCannotSetPinButExplicitDomainCan(t *testing.T) {
	origin := testOutpoint(89, 0)
	fake := &fakeTXTLookup{records: []string{"ordfs=" + origin, "pin-seq 0", "pin-outpoint " + testOutpoint(90, 0)}}
	p, allow, _ := newTestPolicy(t, "origin "+origin+"\n", fake)
	got, pin, ok := p.AllowedWithPin(context.Background(), "site.example")
	if !ok || got != origin || pin.Kind != "" {
		t.Fatalf("TXT-derived site = %q %#v %v", got, pin, ok)
	}
	if err := os.WriteFile(allow.path, []byte("origin "+origin+"\ndomain site.example pin-seq 0\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	allow.Reload()
	got, pin, ok = p.AllowedWithPin(context.Background(), "site.example")
	if !ok || got != origin || pin != (sitesfile.Pin{Kind: "pin-seq", Sequence: 0}) {
		t.Fatalf("explicit domain = %q %#v %v", got, pin, ok)
	}
}

func TestConflictingPinsWithdrawScopeAndKeepHostPins(t *testing.T) {
	origin, first, second := testOutpoint(91, 0), testOutpoint(92, 0), testOutpoint(93, 0)
	fake := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	p, _, _ := newTestPolicy(t, "origin "+origin+" pin-seq 0\ndomain first.example pin-seq 0\ndomain second.example pin-seq 1\n", fake)
	origins, pins := p.PinnedTrackedOrigins(context.Background(), 10)
	if len(origins) != 1 || pins[origin].Kind != "conflict" {
		t.Fatalf("tracked origins = %v, pins = %#v", origins, pins)
	}
	if !p.PinConflict(context.Background(), sitesfile.Entry{Kind: "domain", Value: "first.example", Pin: sitesfile.Pin{Kind: "pin-seq", Sequence: 0}}) ||
		!p.PinConflict(context.Background(), sitesfile.Entry{Kind: "domain", Value: "second.example", Pin: sitesfile.Pin{Kind: "pin-seq", Sequence: 1}}) {
		t.Fatal("conflicting entries were not marked")
	}
	for host, want := range map[string]int{"first.example": 0, "second.example": 1} {
		if _, pin, ok := p.AllowedWithPin(context.Background(), host); !ok || pin.Kind != "pin-seq" || pin.Sequence != want {
			t.Fatalf("%s pin = %#v, allowed %v", host, pin, ok)
		}
	}
	c := newIndexContent()
	c.set(origin, "<html></html>")
	v := &indexVersions{chains: map[string][]string{origin: {origin, first, second}}}
	x, _ := newTestIndex(t, c, v, nil)
	x.SetPins(pins)
	x.SetOrigins(origins)
	x.round(context.Background())
	if x.Has(origin) {
		t.Fatal("conflicting pin published an origin scope")
	}
}

func TestPinnedTrackedOriginsFindsConflictsBeyondCap(t *testing.T) {
	origin := testOutpoint(94, 0)
	fake := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	p, _, _ := newTestPolicy(t, "origin "+origin+" pin-seq 1\ndomain old.example pin-seq 0\n", fake)
	origins, pins := p.PinnedTrackedOrigins(context.Background(), 1)
	if len(origins) != 1 || origins[0] != origin || pins[origin].Kind != "conflict" {
		t.Fatalf("tracked origins at cap = %v, pins = %#v", origins, pins)
	}
}

func TestScopeIndexPinWithdrawsNewerRootsAndClearRestoresThem(t *testing.T) {
	origin, pinned, newer := testOutpoint(95, 0), testOutpoint(96, 0), testOutpoint(97, 0)
	v := &trackedVersions{versions: map[string][]string{origin: {origin, pinned, newer}}, pending: map[string]bool{}, immutable: map[string]bool{}}
	if got, err := NewPinnedVersions(v, origin, sitesfile.Pin{Kind: "pin-seq", Sequence: 1}).Latest(origin); err != nil || got != pinned {
		t.Fatalf("pin resolve = %q %v", got, err)
	}
	x, _ := newTestIndex(t, newIndexContent(), v, nil)
	x.SetOrigins([]string{origin})
	x.SetPins(map[string]sitesfile.Pin{origin: {Kind: "pin-seq", Sequence: 1}})
	x.round(context.Background())
	if !x.Has(pinned) || x.Has(newer) {
		t.Fatalf("pinned roots: pinned=%v newer=%v", x.Has(pinned), x.Has(newer))
	}
	x.SetPins(nil)
	x.round(context.Background())
	if !x.Has(newer) {
		t.Fatal("clearing the pin did not restore newer roots")
	}
}

func TestScopeIndexReorgedPinWarning(t *testing.T) {
	f := newVersionedFixture()
	x, logs := newTestIndex(t, f.g, f.v, nil)
	now := time.Unix(1_800_000_000, 0)
	x.now = func() time.Time { return now }
	x.SetOrigins([]string{f.origin})
	x.SetPins(map[string]sitesfile.Pin{f.origin: {Kind: "pin-outpoint", Outpoint: f.v1}})
	x.round(t.Context())
	if !x.Has(f.v1) {
		t.Fatal("pinned version did not enter scope before the reorg")
	}

	f.v.versions[f.origin] = []string{f.origin}
	now = now.Add(time.Minute)
	x.round(t.Context())
	if x.Has(f.v1) {
		t.Fatal("reorged pin is still in scope")
	}
	got := logs.String()
	if !strings.Contains(got, "an origin's latest version is unavailable") ||
		!strings.Contains(got, `reason="pinned version unavailable"`) ||
		strings.Contains(got, f.origin) || strings.Contains(got, f.v1) {
		t.Fatalf("expected a fixed stale-pin warning without outpoints, got %q", got)
	}
}

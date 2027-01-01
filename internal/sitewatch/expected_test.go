package sitewatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/ordtrack"
	"github.com/BSVanon/Anvil/internal/testlog"
)

func TestWatchExpectedPublicationFence(t *testing.T) {
	s := newExpectedRunner([]string{siteA}).sites[siteA]
	a := Observation{Identity: Identity{Tip: "a", Content: "map-a"}, Epoch: 1}
	begin := func(ctx context.Context, o Observation) sitePass {
		p := s.begin(ctx)
		if !p.observe(o, true, func() {}) {
			t.Fatal("latest observation rejected")
		}
		return p
	}
	stale := func(p sitePass) {
		t.Helper()
		if publishPart(p, configPart, "header_dropped", false, nil) ||
			publishPart(p, historyPart, &historySet{}, false, nil) ||
			p.publishGateway("test", "old_result", false) {
			t.Fatal("obsolete work published")
		}
	}
	a1 := begin(t.Context(), a)
	sample := s.value.Load()
	b := a1
	if !b.observe(Observation{Identity: Identity{Tip: "b", Content: "map-b"}}, true, func() {}) {
		t.Fatal("branch B observation rejected")
	}
	a.Epoch = 3
	a2 := b
	if !a2.observe(a, true, func() {}) {
		t.Fatal("replacement A observation rejected")
	}
	if a2.obs != a1.obs+2 || sample.Epoch != 1 {
		t.Fatal("ABA lost its generation or mutated a sampled value")
	}
	stale(a1)
	stale(b)
	newer := begin(t.Context(), a)
	stale(a2)
	if !publishPart(newer, configPart, "none", false, nil) ||
		!publishPart(newer, historyPart, &historySet{}, false, nil) ||
		!newer.publishGateway("test", "current_result", false) {
		t.Fatal("current work rejected")
	}
	stale(a2)
	if configRow(siteA, sample).Status != doctor.StatusSkipped || configRow(siteA, s.value.Load()).Status != doctor.StatusOK {
		t.Fatal("reader saw a crossed config verdict")
	}
	ctx, cancel := context.WithCancel(t.Context())
	expired := begin(ctx, a)
	cancel()
	stale(expired)
	if !expired.publishGateway("test", "incomplete", true) {
		t.Fatal("owning pass could not publish its final diagnostic")
	}
}

func TestWatchExpectedConfigAndPrivacy(t *testing.T) {
	store, err := Open(t.TempDir(), Config{Sites: map[string]SiteConfig{siteA: {Origin: point(100)}}})
	if err != nil {
		t.Fatal(err)
	}
	capture := testlog.Start(t)
	const marker = "private-canary-path-header"
	latest := point(1)
	var failure error
	fetch := func(_ context.Context, outpoint string) ([]byte, string, error) {
		switch outpoint {
		case point(1), point(2):
			config := point(3)
			if outpoint == point(2) {
				config = point(4)
			}
			return fmt.Appendf(nil, `{"index.html":%q,%q:%q,"%s":%q}`, point(5), "_anvil/site.json", config, marker, point(6)), "ord-fs/json", nil
		case point(3):
			return []byte(`{"v":1,"headers":{"Content-Security-Policy":"` + marker + `"}}`), "text/plain", nil
		case point(4):
			return []byte(`{"v":1,"headers":{"content-security-policy":"\n` + marker + `"}}`), "text/plain", nil
		}
		return nil, "", errors.New(marker)
	}
	r := NewRunner(store, RunnerConfig{ReadContent: fetch, Interval: time.Second,
		Resolve: func(context.Context, string, int) (content.VersionLocation, error) {
			return content.VersionLocation{Outpoint: latest, ContentOutpoint: latest}, failure
		}})
	check := func(code string, epoch uint64) {
		t.Helper()
		r.Pass(t.Context())
		row := r.DoctorResults()[1]
		if row.Fields["code"] != code || row.AlertEpoch() != epoch || row.Fields["alert_key"] != doctor.AlertKey("site", siteA) {
			t.Fatalf("config row = %+v, want %s at %d", row, code, epoch)
		}
	}
	check("none", 0)
	latest = point(2)
	check("header_dropped", 1)
	check("header_dropped", 1)
	failure = errors.New(marker)
	check("header_dropped", 1)
	failure = content.ErrNotTracked
	check("not_tracked", 1)
	logs := capture.Finish()
	for _, forbidden := range []string{marker, siteA, point(1), point(2), point(100)} {
		if strings.Contains(logs.Log+logs.Stdout+logs.Stderr, forbidden) {
			t.Fatal("expected-content pass leaked watched data")
		}
	}
}

func TestWatchVerifiedHistoryChurn(t *testing.T) {
	cache := &newExpectedRunner(nil).history
	read := func(branch string, calls *int) ReadWatchedLink {
		return func(_ context.Context, origin string, seq int) (ordtrack.WatchedLink, error) {
			(*calls)++
			prev := fmt.Sprint(seq - 1)
			if seq > 67 {
				prev += branch
			}
			out := fmt.Sprint(seq)
			if seq > 66 {
				out += branch
			}
			return ordtrack.WatchedLink{Origin: origin, Seq: seq, Outpoint: out, Content: out, Prev: prev}, nil
		}
	}
	walk := func(branch string, lookups int) *historySet {
		t.Helper()
		calls := 0
		tip := "70" + branch
		got := cache.walk(t.Context(), "0", Identity{Tip: tip, Content: tip, Seq: 70}, read(branch, &calls))
		if got == nil || len(got.content) != 64 || calls != lookups {
			t.Fatalf("branch %q: history=%v, lookups=%d, want complete with %d lookups", branch, got != nil, calls, lookups)
		}
		if _, mixed := got.content["69-original"]; mixed && branch != "-original" {
			t.Fatal("abandoned branch survived in current history")
		}
		for seq := 7; seq <= 70; seq++ {
			want := fmt.Sprint(seq)
			if seq > 66 {
				want += branch
			}
			if _, ok := got.content[want]; !ok {
				t.Fatalf("missing content at sequence %d", seq)
			}
		}
		return got
	}
	pinned := walk("-original", 64)
	cache.pin(siteA, pinned)
	cache.pin(siteB, pinned)
	cache.pin(siteA, nil)
	for n := range 700 {
		walk(fmt.Sprintf("-%d", n), 4)
	}
	walk("-original", 0)
	calls := 0
	if set := cache.walk(t.Context(), "0", Identity{Tip: "70-b", Content: "70-b", Seq: 70}, read("-a", &calls)); set != nil {
		t.Fatal("mismatched branch completed")
	}
}

func TestWatchHistoryChurnAtPinnedCapacity(t *testing.T) {
	cache := &newExpectedRunner(nil).history
	const capacity = 16 * versionHistorySize
	for i := range 16 {
		origin := fmt.Sprintf("origin-%d", i)
		set := &historySet{}
		for seq := range versionHistorySize {
			set.links = append(set.links, ordtrack.WatchedLink{Origin: origin, Outpoint: fmt.Sprint(seq), Seq: seq})
		}
		cache.pin(origin, set)
	}
	for i := range capacity + cache.lru.limit + 1 {
		out := fmt.Sprint(i)
		cache.remember(linkKey{"fork", out}, ordtrack.WatchedLink{Outpoint: out})
	}
	if len(cache.pinned) != capacity || len(cache.lru.items) != cache.lru.limit {
		t.Fatalf("pinned=%d, LRU=%d", len(cache.pinned), len(cache.lru.items))
	}
	for i := range 16 {
		origin := fmt.Sprintf("origin-%d", i)
		for seq := range versionHistorySize {
			link, ok := cache.lookup(linkKey{origin, fmt.Sprint(seq)})
			if !ok || link.Origin != origin || link.Seq != seq {
				t.Fatalf("lost pinned link %s/%d", origin, seq)
			}
		}
	}
}

func TestWatchHistoryRejectsBranchSwitchMidWalk(t *testing.T) {
	cache := &newExpectedRunner(nil).history
	a := Identity{Tip: "a2", Content: "a2", Seq: 2}
	b := Identity{Tip: "b2", Content: "b2", Seq: 2}
	switched := false
	read := func(_ context.Context, origin string, seq int) (ordtrack.WatchedLink, error) {
		link := ordtrack.WatchedLink{Origin: origin, Seq: seq}
		if !switched && seq == 2 {
			switched = true
			link.Outpoint, link.Prev = "a2", "a1"
		} else {
			switch seq {
			case 2:
				link.Outpoint, link.Prev = "b2", "b1"
			case 1:
				link.Outpoint, link.Prev = "b1", origin
			case 0:
				link.Outpoint = origin
			}
		}
		link.Content = link.Outpoint
		return link, nil
	}
	if set := cache.walk(t.Context(), "root", a, read); set != nil {
		t.Fatalf("mixed history published: %+v", set)
	}
	if _, ok := cache.lookup(linkKey{"root", "a1"}); ok {
		t.Fatal("branch B's link was cached as branch A's predecessor")
	}
	set := cache.walk(t.Context(), "root", b, read)
	if set == nil || len(set.content) != 3 {
		t.Fatalf("branch B did not complete: %+v", set)
	}
	if _, mixed := set.content["a2"]; mixed {
		t.Fatal("branch B contains branch A's content")
	}
}

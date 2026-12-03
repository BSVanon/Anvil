package gaspstatus

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTracker_OversizeSamplesStayBounded(t *testing.T) {
	tr := New(60)
	for i := 0; i < 10_000; i++ {
		tr.RecordOversizeSkip("peer", "topic", fmt.Sprintf("outpoint-%05d", i))
	}
	if tr.oversizeCount != 10_000 {
		t.Fatalf("oversize count = %d, want 10000", tr.oversizeCount)
	}
	if len(tr.oversize) != maxOversizeSamples || len(tr.oversizeOrder) != maxOversizeSamples {
		t.Fatalf("oversize samples map/order = %d/%d, want %d", len(tr.oversize), len(tr.oversizeOrder), maxOversizeSamples)
	}
	warning := tr.OversizeSkipWarning()
	if !strings.Contains(warning, "10000") || strings.Contains(warning, "outpoint-00000") || !strings.Contains(warning, "outpoint-09999") {
		t.Fatalf("bounded warning = %q", warning)
	}
}

func TestTracker_UnavailableSkipHasIndependentCounterAndWarning(t *testing.T) {
	tr := New(60)
	tr.RecordUnavailableSkip("peer", "topic", "outpoint")
	if tr.unavailableCount != 1 {
		t.Fatalf("unavailable count = %d, want 1", tr.unavailableCount)
	}
	if !tr.HasUnavailableSkip("peer", "topic", "outpoint") {
		t.Fatal("unavailable skip was not retained")
	}
	warning := tr.UnavailableSkipWarning()
	if !strings.Contains(warning, "skipped 1 permanently unavailable output") || strings.Contains(warning, "oversize") {
		t.Fatalf("unavailable warning = %q", warning)
	}
	if warning := tr.OversizeSkipWarning(); warning != "" {
		t.Fatalf("unavailable skip changed oversize warning: %q", warning)
	}
}

func TestTracker_LifecycleAndSnapshot(t *testing.T) {
	clk := time.Unix(1700000000, 0)
	tr := newWithClock(1800, func() time.Time { return clk })

	// Fresh: disabled, never synced, interval carried through.
	if s := tr.Snapshot(); s.Enabled || s.InitialSyncDone || s.LastSyncUnix != 0 || s.IntervalSecs != 1800 {
		t.Fatalf("fresh tracker must be disabled/unsynced with interval 1800, got %+v", s)
	}

	// MarkEnabled flips Enabled only — NOT initial-sync-done (a running-but-not-
	// yet-synced node must not look settled).
	tr.MarkEnabled()
	if s := tr.Snapshot(); !s.Enabled || s.InitialSyncDone {
		t.Fatalf("MarkEnabled must set Enabled only, got %+v", s)
	}

	// RecordSuccess sets initial-sync-done + stamps the time.
	tr.RecordSuccess()
	if s := tr.Snapshot(); !s.InitialSyncDone || s.LastSyncUnix != clk.Unix() {
		t.Fatalf("RecordSuccess must set InitialSyncDone + LastSyncUnix, got %+v", s)
	}
}

func TestTracker_ConcurrentSafe(t *testing.T) {
	tr := New(60)
	tr.MarkEnabled()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(4)
		go func() { defer wg.Done(); tr.RecordSuccess() }()
		go func() { defer wg.Done(); _ = tr.Snapshot() }()
		go func() { defer wg.Done(); tr.RecordPeerRefusal("https://b.invalid", "ERR_B") }()
		go func() { defer wg.Done(); _ = tr.PeerRefusalWarning() }()
	}
	wg.Wait()
	if s := tr.Snapshot(); !s.InitialSyncDone || !s.Enabled {
		t.Fatalf("expected enabled + synced after concurrent ops, got %+v", s)
	}
}

func TestTracker_PeerRefusalWarningIsStableAndClearable(t *testing.T) {
	tr := New(60)
	tr.RecordPeerRefusal("https://z.invalid", "ERR_Z")
	tr.RecordPeerRefusal("https://a.invalid", "ERR_A")
	warning := tr.PeerRefusalWarning()
	if strings.Index(warning, "https://a.invalid") > strings.Index(warning, "https://z.invalid") {
		t.Fatalf("warning is not sorted: %q", warning)
	}
	tr.ClearPeerRefusal("https://a.invalid")
	if warning = tr.PeerRefusalWarning(); strings.Contains(warning, "a.invalid") || !strings.Contains(warning, "z.invalid") {
		t.Fatalf("warning after clear = %q", warning)
	}
}

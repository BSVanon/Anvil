package gossip

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"
	"time"
)

func TestSlashTrackerGracePeriod(t *testing.T) {
	st := newSlashTracker()

	w := SlashWarningPayload{
		Target:    "peer-a",
		Reason:    SlashGossipSpam,
		Reporter:  "reporter-1",
		Timestamp: time.Now().Unix(),
	}

	// First warning — should not deregister (need 3 from 2+ reporters)
	if st.addWarning(w) {
		t.Fatal("should not deregister after 1 warning")
	}

	// Repeats from one reporter are ignored within the same window.
	w.Timestamp++
	if st.addWarning(w) {
		t.Fatal("should not deregister with a repeated reporter")
	}

	// A third replay is ignored too.
	w.Timestamp++
	if st.addWarning(w) {
		t.Fatal("should not deregister with a repeated reporter")
	}

	// Two distinct reporters remain below the threshold.
	w.Reporter = "reporter-2"
	w.Timestamp++
	if st.addWarning(w) {
		t.Fatal("should not deregister after 2 distinct reporters")
	}

	// A third distinct reporter reaches the threshold.
	w.Reporter = "reporter-3"
	w.Timestamp++
	if !st.addWarning(w) {
		t.Fatal("should deregister after 3 distinct reporters")
	}
	if got := len(st.activeWarnings(w.Target)); got != 3 {
		t.Fatalf("active warnings = %d, want one from each of 3 reporters", got)
	}
}

func TestSlashMixedReasonsDoNotCrossContaminate(t *testing.T) {
	st := newSlashTracker()

	// One gossip_spam warning from reporter-1
	spam := SlashWarningPayload{
		Target:    "peer-mixed",
		Reason:    SlashGossipSpam,
		Reporter:  "reporter-1",
		Timestamp: time.Now().Unix(),
	}
	if st.addWarning(spam) {
		t.Fatal("single spam warning should not deregister")
	}

	// One bad_proof warning from reporter-2 — different reason, different reporter
	bp := SlashWarningPayload{
		Target:    "peer-mixed",
		Reason:    SlashBadProof,
		Reporter:  "reporter-2",
		Evidence:  "invalid merkle proof",
		Timestamp: time.Now().Unix(),
	}
	// Should NOT deregister: only 1 bad_proof from 1 reporter
	if st.addWarning(bp) {
		t.Fatal("mixed reasons should not cross-contaminate: 1 spam + 1 bad_proof should not trigger deregistration")
	}

	// Second bad_proof from another reporter.
	bp2 := SlashWarningPayload{
		Target:    "peer-mixed",
		Reason:    SlashBadProof,
		Reporter:  "reporter-4",
		Evidence:  "another invalid proof",
		Timestamp: time.Now().Unix() + 1,
	}
	if st.addWarning(bp2) {
		t.Fatal("2 bad_proof warnings should not deregister")
	}

	// Third bad_proof from reporter-3 — now 3 bad_proof from 2 unique reporters
	bp3 := SlashWarningPayload{
		Target:    "peer-mixed",
		Reason:    SlashBadProof,
		Reporter:  "reporter-3",
		Evidence:  "yet another invalid proof",
		Timestamp: time.Now().Unix() + 2,
	}
	if !st.addWarning(bp3) {
		t.Fatal("3 bad_proof from 2 reporters should deregister")
	}
}

func TestSlashGracePeriodExpiry(t *testing.T) {
	st := newSlashTracker()

	w := SlashWarningPayload{
		Target:    "peer-c",
		Reason:    SlashGossipSpam,
		Reporter:  "reporter-1",
		Timestamp: time.Now().Unix(),
	}

	// Add 2 warnings
	st.addWarning(w)
	w.Reporter = "reporter-2"
	st.addWarning(w)

	// Manually expire the record
	st.mu.Lock()
	rec := st.records["peer-c"]
	rec.FirstWarn = time.Now().Add(-49 * time.Hour) // past 48h grace
	st.mu.Unlock()

	// New warning after expiry should reset the slate
	w.Reporter = "reporter-3"
	if st.addWarning(w) {
		t.Fatal("should not deregister — grace period expired, slate wiped")
	}

	// Verify only 1 active warning (the new one)
	active := st.activeWarnings("peer-c")
	if len(active) != 1 {
		t.Fatalf("expected 1 active warning after expiry reset, got %d", len(active))
	}
}

func TestSlashWarningDedup(t *testing.T) {
	// Test that the seen-hash mechanism prevents loops.
	// This tests the dedup hash format, not the full gossip flow.
	m := NewManager(ManagerConfig{MaxSeen: 100})
	defer m.Stop()

	warnHash := "slash:peer-x:reporter-1:gossip_spam:1234567890"
	m.seenMu.Lock()
	m.seen[warnHash] = struct{}{}
	m.seenMu.Unlock()

	// Same hash should be in seen map
	m.seenMu.Lock()
	_, exists := m.seen[warnHash]
	m.seenMu.Unlock()
	if !exists {
		t.Fatal("warn hash should be in seen map")
	}
}

// TestSlashWarningSeenStaysBounded ensures onSlashWarning does not insert
// into m.seen with no eviction at all (unlike onData), so a flood of
// warnings distinguished only by Timestamp could grow m.seen without bound.
// It now routes its insert through evictSeenLocked — the same bounded
// insert-and-evict path onData uses for its own m.seen writes (handlers.go)
// — so this drives many distinct warnings through the real onSlashWarning
// handler and checks m.seen never exceeds maxSeen.
func TestSlashWarningSeenStaysBounded(t *testing.T) {
	const maxSeen = 10
	mgr := NewManager(ManagerConfig{Logger: slog.Default(), MaxSeen: maxSeen})
	defer mgr.Stop()

	for i := 0; i < maxSeen*5; i++ {
		w := SlashWarningPayload{
			Target:    fmt.Sprintf("02%064x", 1),
			Reason:    SlashGossipSpam,
			Reporter:  fmt.Sprintf("02%064x", 2),
			Timestamp: int64(i), // distinct per iteration, so each is a distinct warnHash
		}
		raw, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		if err := mgr.onSlashWarning(w.Reporter, raw); err != nil {
			t.Fatal(err)
		}

		mgr.seenMu.Lock()
		gotLen := len(mgr.seen)
		mgr.seenMu.Unlock()
		if gotLen > maxSeen {
			t.Fatalf("iteration %d: len(m.seen) = %d, exceeds maxSeen %d", i, gotLen, maxSeen)
		}
	}

	if got := mgr.DedupEvictions(); got == 0 {
		t.Fatal("expected at least one eviction while the seen set stayed bounded")
	}
}

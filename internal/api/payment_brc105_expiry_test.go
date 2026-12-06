package api

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func brc105JournalHas(t *testing.T, dir, text string) bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, brc105PrefixFile))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(raw), text)
}

// An expired prefix's identity tag leaves the journal from the sweep timer
// with no further issue, and a live prefix keeps its identity binding.
func TestBRC105ExpiredIdentityTagLeavesDiskFromTimer(t *testing.T) {
	dir := t.TempDir()
	store, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.close() })
	base := time.Now()
	var offset atomic.Int64
	store.now = func() time.Time { return base.Add(time.Duration(offset.Load())) }
	if err := store.issue("old-prefix", "expired-identity-tag"); err != nil {
		t.Fatal(err)
	}
	offset.Store(int64(brc105PrefixTTL - time.Minute))
	if err := store.issue("live-prefix", "live-identity-tag"); err != nil {
		t.Fatal(err)
	}
	if !brc105JournalHas(t, dir, "expired-identity-tag") {
		t.Fatal("setup: the tag should be in the journal before it expires")
	}
	// Past the first prefix's TTL plus one sweep interval, no new issue.
	offset.Store(int64(brc105PrefixTTL + brc105PrefixSweepEvery))
	store.startSweep(10 * time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for brc105JournalHas(t, dir, "expired-identity-tag") {
		if time.Now().After(deadline) {
			t.Fatal("expired identity tag still in the prefix journal after the sweep")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := store.claim("live-prefix", "live-identity-tag", "txid-live"); err != nil {
		t.Fatalf("live prefix lost its identity binding: %v", err)
	}
	if err := store.claim("live-prefix", "other-identity", "txid-other"); err == nil {
		t.Fatal("a claimed prefix claimed again")
	}
}

// The same removal happens at startup, with no timer and no traffic.
func TestBRC105ExpiredIdentityTagLeavesDiskAtStartup(t *testing.T) {
	dir := t.TempDir()
	store, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	long := time.Now().Add(-3 * brc105PrefixTTL)
	store.now = func() time.Time { return long }
	if err := store.issue("old-prefix", "expired-identity-tag"); err != nil {
		t.Fatal(err)
	}
	store.now = time.Now
	if err := store.issue("live-prefix", "live-identity-tag"); err != nil {
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	if !brc105JournalHas(t, dir, "expired-identity-tag") {
		t.Fatal("setup: the tag should be in the journal before the restart")
	}
	restarted, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.close() })
	if brc105JournalHas(t, dir, "expired-identity-tag") {
		t.Fatal("expired identity tag survived the restart in the prefix journal")
	}
	if err := restarted.claim("live-prefix", "live-identity-tag", "txid-live"); err != nil {
		t.Fatalf("live prefix after restart: %v", err)
	}
}

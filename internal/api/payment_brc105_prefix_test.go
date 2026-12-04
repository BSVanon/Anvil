package api

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestBRC105PrefixStoreSingleUseSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	store, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return now }
	if err := store.issue("issued-prefix", "identity"); err != nil {
		t.Fatal(err)
	}
	if err := store.issue("expiring-prefix", "identity"); err != nil {
		t.Fatal(err)
	}
	if err := store.claim("issued-prefix", "identity", "transaction-id"); err != nil {
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.close() })
	restarted.now = func() time.Time { return now.Add(time.Minute) }
	if err := restarted.claim("issued-prefix", "identity", "other-transaction"); !errors.Is(err, errBRC105PrefixUsed) {
		t.Fatalf("used prefix after restart: %v", err)
	}
	if err := restarted.claim("never-issued", "identity", "transaction-id"); !errors.Is(err, errBRC105PrefixUnknown) {
		t.Fatalf("unknown prefix: %v", err)
	}
	restarted.now = func() time.Time { return now.Add(brc105PrefixTTL) }
	if err := restarted.claim("expiring-prefix", "identity", "transaction-id"); !errors.Is(err, errBRC105PrefixExpired) {
		t.Fatalf("expired prefix after restart: %v", err)
	}
}

func TestBRC105PrefixJournalCompactsIssueExpireCycles(t *testing.T) {
	dir := t.TempDir()
	store, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	for i := 0; i < 1100; i++ {
		store.now = func() time.Time { return now }
		if err := store.issue(fmt.Sprintf("prefix-%04d", i), fmt.Sprintf("identity-%04d", i)); err != nil {
			t.Fatal(err)
		}
		now = now.Add(brc105PrefixTTL)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir + "/" + brc105PrefixFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 32<<10 {
		t.Fatalf("journal grew to %d bytes after issue-expire cycles", info.Size())
	}
}

func TestBRC105PrefixCompactionRestartKeepsUsedAndLive(t *testing.T) {
	dir := t.TempDir()
	store, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	store.now = func() time.Time { return now }
	if err := store.issue("used-prefix", "used-identity"); err != nil {
		t.Fatal(err)
	}
	if err := store.claim("used-prefix", "used-identity", "used-txid"); err != nil {
		t.Fatal(err)
	}
	if err := store.issue("live-prefix", "live-identity"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1024; i++ {
		if err := store.issue(fmt.Sprintf("filler-%04d", i), fmt.Sprintf("filler-identity-%04d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := openBRC105PrefixStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.close() })
	restarted.now = func() time.Time { return now }
	if err := restarted.claim("used-prefix", "used-identity", "other-txid"); !errors.Is(err, errBRC105PrefixUsed) {
		t.Fatalf("used prefix after compacted restart: %v", err)
	}
	if err := restarted.claim("live-prefix", "live-identity", "live-txid"); err != nil {
		t.Fatalf("live prefix after compacted restart: %v", err)
	}
}

func TestBRC105PrefixStoreExpiresAndBoundsIssuedPrefixes(t *testing.T) {
	store, err := openBRC105PrefixStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.close() })
	now := time.Unix(1_800_000_000, 0)
	store.now = func() time.Time { return now }
	if err := store.issue("expiring-prefix", "identity"); err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return now.Add(brc105PrefixTTL) }
	if err := store.claim("expiring-prefix", "identity", "transaction-id"); !errors.Is(err, errBRC105PrefixExpired) {
		t.Fatalf("expired prefix: %v", err)
	}

	store.mu.Lock()
	store.entries = make(map[string]brc105PrefixEntry, brc105PrefixCapacity)
	for i := 0; i < brc105PrefixCapacity; i++ {
		store.entries[string(rune(i+1))] = brc105PrefixEntry{expires: now.Add(2 * brc105PrefixTTL), identity: string(rune(i + 1))}
	}
	store.mu.Unlock()
	store.now = func() time.Time { return now }
	if err := store.issue("one-too-many", "new-identity"); !errors.Is(err, errBRC105PrefixFull) {
		t.Fatalf("full store: %v", err)
	}
}

func TestBRC105PrefixStoreRefusesSecondClaim(t *testing.T) {
	store, err := openBRC105PrefixStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.close() })
	if err := store.issue("prefix", "identity"); err != nil {
		t.Fatal(err)
	}
	if err := store.claim("prefix", "identity", "transaction-id"); err != nil {
		t.Fatal(err)
	}
	if err := store.claim("prefix", "identity", "transaction-id"); !errors.Is(err, errBRC105PrefixUsed) {
		t.Fatalf("second claim: %v", err)
	}
}

func TestBRC105OutstandingPrefixLimitIsPerIdentity(t *testing.T) {
	store, err := openBRC105PrefixStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.close() })
	for i := 0; i < brc105PrefixPerIdentity; i++ {
		if err := store.issue(fmt.Sprintf("first-%02d", i), "first-identity"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.issue("first-over-limit", "first-identity"); !errors.Is(err, errBRC105PrefixFull) {
		t.Fatalf("over-limit identity issue = %v", err)
	}
	if err := store.issue("other-prefix", "other-identity"); err != nil {
		t.Fatalf("other identity issue = %v", err)
	}
}

package gossip

import (
	"fmt"
	"testing"
	"time"
)

func TestIdentityRemovalTombstonesStayBounded(t *testing.T) {
	m := NewManager(ManagerConfig{})
	defer m.Stop()
	for i := 0; i < 100_000; i++ {
		m.removePeerWithReason(fmt.Sprintf("02%064x", i), "test_removal")
	}

	m.mu.RLock()
	entries := len(m.identityRemovalSeq)
	ordered := m.identityRemovalAge.oldest.Len()
	_, oldestPresent := m.identityRemovalSeq[fmt.Sprintf("02%064x", 0)]
	_, newestPresent := m.identityRemovalSeq[fmt.Sprintf("02%064x", 99_999)]
	m.mu.RUnlock()
	if entries > maxIdentityRemovals {
		t.Fatalf("identity tombstones = %d, want <= %d", entries, maxIdentityRemovals)
	}
	if ordered != entries {
		t.Fatalf("identity tombstone order = %d, entries = %d", ordered, entries)
	}
	if oldestPresent || !newestPresent {
		t.Fatalf("oldest present = %v, newest present = %v; want false, true", oldestPresent, newestPresent)
	}
}

func TestIdentityRemovalTombstonesValidateAndExpire(t *testing.T) {
	m := NewManager(ManagerConfig{})
	defer m.Stop()
	identity := fmt.Sprintf("02%064x", 1)
	now := time.Now()

	m.mu.Lock()
	m.recordIdentityRemovalLocked("not-an-identity", 10, now)
	m.recordIdentityRemovalLocked(identity, 10, now.Add(-identityRemovalTTL-time.Second))
	invalidRecorded := len(m.identityRemovalSeq) != 1
	expiredBlocks := m.identityRemovedBeforeLocked(identity, 5, now)
	remaining := len(m.identityRemovalSeq)
	m.recordIdentityRemovalLocked(identity, 10, now)
	freshBlocks := m.identityRemovedBeforeLocked(identity, 5, now)
	newerBlocks := m.identityRemovedBeforeLocked(identity, 11, now)
	m.mu.Unlock()

	if invalidRecorded {
		t.Fatal("non-identity removal was recorded")
	}
	if expiredBlocks || remaining != 0 {
		t.Fatalf("expired tombstone blocks = %v, remaining = %d; want false, 0", expiredBlocks, remaining)
	}
	if !freshBlocks || newerBlocks {
		t.Fatalf("fresh tombstone blocks old/new connections = %v/%v, want true/false", freshBlocks, newerBlocks)
	}
}

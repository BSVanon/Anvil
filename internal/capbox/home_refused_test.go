package capbox

import (
	"testing"
	"time"
)

// A snapshot the retired-delete horizon refuses is reported as refused, not as
// an unchanged copy, so the gossip layer does not acknowledge it as applied.
func TestHorizonRefusedSnapshotReportsRefusedOutcome(t *testing.T) {
	owner := testOwner(t)
	h := &snapshotHarness{harness: newHarness(t, Options{MaxBoxesPerOwner: 2})}
	h.store.SetHomeHook(func(event HomeEvent) {
		if event.Setup != nil {
			h.setups = append(h.setups, *event.Setup)
		}
	})
	var stale HomeSetupCopy
	for cycle := range 3 {
		h.clock.Advance(time.Hour)
		created := retireQueueCycle(t, h, owner)
		if cycle == 0 {
			stale = created
		}
	}
	result, err := h.store.ApplyHomeSetupResult(stale)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != HomeCopyRefused {
		t.Fatalf("horizon-refused snapshot outcome = %d, want HomeCopyRefused (%d)", result.Outcome, HomeCopyRefused)
	}
	if applied, err := h.store.ApplyHomeSetup(stale); err != nil || applied {
		t.Fatalf("ApplyHomeSetup of a refused snapshot = %t err=%v, want false nil", applied, err)
	}
	// A repeat of a copy this home holds stays Unchanged, never Refused.
	later := newSnapshotHarness(t)
	later.clock.Advance(4 * time.Hour)
	later.create(t, owner, QueueOptions{})
	copy := later.last(t)
	if first, err := h.store.ApplyHomeSetupResult(copy); err != nil || first.Outcome != HomeCopyStored {
		t.Fatalf("first apply = %+v err=%v", first, err)
	}
	if again, err := h.store.ApplyHomeSetupResult(copy); err != nil || again.Outcome != HomeCopyUnchanged {
		t.Fatalf("repeat apply = %+v err=%v, want Unchanged", again, err)
	}
}

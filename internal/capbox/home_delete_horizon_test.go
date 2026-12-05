package capbox

import (
	"bytes"
	"testing"
	"time"
)

// retireQueueCycle creates a queue, deletes it and retires its marker as if
// every co-home had acknowledged it; it returns the live version-1 snapshot.
func retireQueueCycle(t *testing.T, h *snapshotHarness, owner string) HomeSetupCopy {
	t.Helper()
	queue, _ := h.create(t, owner, QueueOptions{})
	created := h.last(t)
	if created.ID != queue.ID || created.Deleted {
		t.Fatalf("create snapshot = %+v", created)
	}
	if err := h.store.Revoke(owner, queue.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.List(owner); err != nil { // purges the revoked queue
		t.Fatal(err)
	}
	if err := h.store.SetHomeSetupDeleteHomes(owner, queue.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	return created
}

func refuseStaleSnapshot(t *testing.T, store *Store, stale HomeSetupCopy, when string) {
	t.Helper()
	if applied, err := store.ApplyHomeSetup(stale); err != nil || applied {
		t.Fatalf("%s: a stale snapshot of a deleted box whose retired entry was dropped was applied=%t err=%v",
			when, applied, err)
	}
	if queues, err := store.List(stale.Owner); err != nil || len(queues) != 0 {
		t.Fatalf("%s: the deleted box is live again: %+v err=%v", when, queues, err)
	}
}

// D11 (F11): once the bounded retired-delete list drops its oldest entries,
// a durable per-owner horizon keeps a stale snapshot of one of those boxes
// from resurrecting it, across a restart of the store, while a box created
// later still copies in.
func TestDroppedRetiredDeleteStillRefusesStaleSnapshot(t *testing.T) {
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
	if raw, err := h.store.db.Get([]byte(prefixHomeDeleteRetired+owner), nil); err != nil ||
		len(raw) == 0 || containsID(raw, stale.ID) {
		t.Fatalf("the oldest retired entry was not dropped from the bounded list: %s err=%v", raw, err)
	}
	refuseStaleSnapshot(t, h.store, stale, "after the drop")

	later := newSnapshotHarness(t)
	later.clock.Advance(4 * time.Hour)
	later.create(t, owner, QueueOptions{})
	if applied, err := h.store.ApplyHomeSetup(later.last(t)); err != nil || !applied {
		t.Fatalf("a box created after the horizon was refused: applied=%t err=%v", applied, err)
	}

	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(h.path, Options{MaxBoxesPerOwner: 2, Now: h.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if applied, err := reopened.ApplyHomeSetup(stale); err != nil || applied {
		t.Fatalf("after a restart: the stale snapshot was applied=%t err=%v", applied, err)
	}
}

func containsID(raw []byte, id string) bool {
	return bytes.Contains(raw, []byte(id))
}

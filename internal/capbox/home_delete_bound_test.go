package capbox

import (
	"errors"
	"testing"

	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestPendingHomeDeletesStayWithinOwnerBoxCap(t *testing.T) {
	const cap = 3
	h := newHarness(t, Options{MaxBoxesPerOwner: cap})
	owner := testOwner(t)
	ownHome, peerHome := testOwner(t), testOwner(t)
	homes := []string{ownHome, peerHome}
	initial := make(map[string]HomeSetupCopy)
	h.store.SetHomeHook(func(event HomeEvent) {
		if event.Setup != nil {
			if event.Setup.Deleted {
				if err := h.store.SetHomeSetupDeleteHomes(owner, event.Setup.ID, homes, []string{ownHome}); err != nil {
					t.Error(err)
				}
			} else if _, exists := initial[event.Setup.ID]; !exists {
				initial[event.Setup.ID] = *event.Setup
			}
		}
	})
	var limitErr error
	for i := 0; i < cap*2; i++ {
		view, _, err := h.store.Create(owner, QueueOptions{})
		if errors.Is(err, ErrBoxLimit) {
			limitErr = err
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.Revoke(owner, view.ID); err != nil {
			t.Fatal(err)
		}
	}
	if !errors.Is(limitErr, ErrBoxLimit) {
		t.Fatalf("churn beyond the cap was not refused: %v", limitErr)
	}
	iter := h.store.db.NewIterator(util.BytesPrefix([]byte(prefixHomeDelete)), nil)
	keys := 0
	for iter.Next() {
		keys++
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		t.Fatal(err)
	}
	if keys > cap {
		t.Fatalf("pending delete keys = %d, want at most %d", keys, cap)
	}
	var deletes []HomeSetupCopy
	if err := h.store.ForEachHomeSetup(owner, func(copy HomeSetupCopy) error {
		if copy.Deleted {
			deletes = append(deletes, copy)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(deletes) != cap {
		t.Fatalf("catch-up delete items = %d, want %d", len(deletes), cap)
	}
	for _, deleted := range deletes {
		if err := h.store.SetHomeSetupDeleteHomes(owner, deleted.ID, homes, []string{ownHome}); err != nil {
			t.Fatal(err)
		}
		if err := h.store.AcknowledgeHomeSetupDelete(owner, deleted.ID, peerHome, homes, []string{ownHome}); err != nil {
			t.Fatal(err)
		}
		if applied, err := h.store.ApplyHomeSetup(initial[deleted.ID]); err != nil || applied {
			t.Fatalf("stale setup resurrected after acknowledgement: applied=%v err=%v", applied, err)
		}
	}
	remaining := 0
	if err := h.store.ForEachHomeSetup(owner, func(copy HomeSetupCopy) error {
		if copy.Deleted {
			remaining++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("acknowledged catch-up delete items = %d, want 0", remaining)
	}
	if _, _, err := h.store.Create(owner, QueueOptions{}); err != nil {
		t.Fatalf("create after delete acknowledgements: %v", err)
	}
}

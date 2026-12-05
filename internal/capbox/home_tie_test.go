package capbox

import "testing"

// snapshotHarness is a home whose setup snapshots are captured as they are
// emitted; last returns the newest one.
type snapshotHarness struct {
	*harness
	setups []HomeSetupCopy
}

func newSnapshotHarness(t *testing.T) *snapshotHarness {
	t.Helper()
	h := &snapshotHarness{harness: newHarness(t, Options{})}
	h.store.SetHomeHook(func(event HomeEvent) {
		if event.Setup != nil {
			h.setups = append(h.setups, *event.Setup)
		}
	})
	return h
}

func (h *snapshotHarness) last(t *testing.T) HomeSetupCopy {
	t.Helper()
	if len(h.setups) == 0 {
		t.Fatal("no setup snapshot was emitted")
	}
	return h.setups[len(h.setups)-1]
}

func revokedAtHome(t *testing.T, h *harness, owner, id string) bool {
	t.Helper()
	revoked := false
	if err := h.store.ForEachHomeSetup(owner, func(copy HomeSetupCopy) error {
		if copy.ID == id && !copy.Deleted {
			revoked = copy.RevokedAt != 0
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return revoked
}

// D10 (F9): two partitioned homes mutate the same queue at the same version,
// a revoke at one and a secret rotation at the other. On reconnect the
// revoked snapshot wins the equal-version tie in either delivery order, so
// the capability ends up revoked at every home.
func TestRevokeWinsEqualVersionTieInEitherOrder(t *testing.T) {
	for _, revokeFirst := range []bool{true, false} {
		owner := testOwner(t)
		a := newSnapshotHarness(t)
		b := newSnapshotHarness(t)
		view, _ := a.create(t, owner, QueueOptions{})
		created := a.last(t)
		if applied, err := b.store.ApplyHomeSetup(created); err != nil || !applied {
			t.Fatalf("apply create at b: applied=%t err=%v", applied, err)
		}
		if err := a.store.Revoke(owner, view.ID); err != nil {
			t.Fatal(err)
		}
		revoked := a.last(t)
		if _, _, err := b.store.Rotate(owner, view.ID); err != nil {
			t.Fatal(err)
		}
		rotated := b.last(t)
		if revoked.Version != rotated.Version || revoked.RevokedAt == 0 || rotated.RevokedAt != 0 {
			t.Fatalf("snapshots are not an equal-version revoke/rotate race: %+v vs %+v", revoked, rotated)
		}
		// Each home receives the other's snapshot; the order differs per case.
		if revokeFirst {
			if applied, err := b.store.ApplyHomeSetup(revoked); err != nil || !applied {
				t.Fatalf("revoke-first: revoke not applied at b: applied=%t err=%v", applied, err)
			}
			if applied, err := a.store.ApplyHomeSetup(rotated); err != nil || applied {
				t.Fatalf("revoke-first: rotate undid the revoke at a: applied=%t err=%v", applied, err)
			}
		} else {
			if applied, err := a.store.ApplyHomeSetup(rotated); err != nil || applied {
				t.Fatalf("rotate-first: rotate undid the revoke at a: applied=%t err=%v", applied, err)
			}
			if applied, err := b.store.ApplyHomeSetup(revoked); err != nil || !applied {
				t.Fatalf("rotate-first: revoke not applied at b: applied=%t err=%v", applied, err)
			}
		}
		for name, h := range map[string]*harness{"a": a.harness, "b": b.harness} {
			if !revokedAtHome(t, h, owner, view.ID) {
				t.Fatalf("revokeFirst=%t: the queue is live at home %s, want revoked everywhere", revokeFirst, name)
			}
		}
	}
}

package capbox

import (
	"errors"
	"testing"
	"time"
)

func TestRapidRotationPreservesGraceAndRefusesOverCap(t *testing.T) {
	h := newHarness(t, Options{RotationGrace: 10 * time.Minute})
	owner := testOwner(t)
	view, firstSecret := h.create(t, owner, QueueOptions{})

	for i := 0; i < maxSecretsPerBox-1; i++ {
		if _, _, err := h.store.Rotate(owner, view.ID); err != nil {
			t.Fatalf("rotation %d: %v", i+1, err)
		}
	}
	_, _, err := h.store.Rotate(owner, view.ID)
	var limit *RotationLimitError
	if !errors.As(err, &limit) {
		t.Fatalf("fourth quick rotation = %v, want rotation limit", err)
	}
	if limit.RetryAfter != 10*time.Minute {
		t.Fatalf("retry after = %v, want 10m", limit.RetryAfter)
	}
	if err := h.send(view.ID, firstSecret, "inside grace"); err != nil {
		t.Fatalf("first secret before deadline: %v", err)
	}

	h.clock.Advance(9*time.Minute + 59*time.Second)
	_, _, err = h.store.Rotate(owner, view.ID)
	if !errors.As(err, &limit) || limit.RetryAfter != time.Second {
		t.Fatalf("rotation one second early = %v, retry %v", err, limit)
	}
	if err := h.send(view.ID, firstSecret, "last second"); err != nil {
		t.Fatalf("first secret one second before deadline: %v", err)
	}
	h.clock.Advance(time.Second)
	if err := h.send(view.ID, firstSecret, "at deadline"); !errors.Is(err, ErrRefused) {
		t.Fatalf("first secret at deadline: %v", err)
	}
	if _, _, err := h.store.Rotate(owner, view.ID); err != nil {
		t.Fatalf("rotation after grace: %v", err)
	}
}

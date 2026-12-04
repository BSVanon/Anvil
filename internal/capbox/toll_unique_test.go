package capbox

import (
	"errors"
	"fmt"
	"testing"
)

func TestTollPoolAttachRefusesDuplicateScripts(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	pool := newPool(t, h.store, owner)
	// Unattached, the pool's items are opaque, so the duplicate is accepted.
	if _, err := h.store.PublishItems(owner, pool, [][]byte{tollScript(1), tollScript(2), tollScript(1)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.store.Create(owner, QueueOptions{
		Mode: ptr(ModePaid), TollSats: ptr(uint64(25)), TollPoolID: ptr(pool),
	}); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("create with a duplicate toll script: %v", err)
	}
	view, _, err := h.store.Create(owner, QueueOptions{Mode: ptr(ModePaid)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Update(owner, view.ID, QueueOptions{
		TollSats: ptr(uint64(25)), TollPoolID: ptr(pool),
	}); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("attach by update with a duplicate toll script: %v", err)
	}
}

func TestTollPoolPublishRefusesDuplicateScripts(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	_, pool := paidTollQueue(t, h, owner, tollScript(1))
	if _, err := h.store.PublishItems(owner, pool, [][]byte{tollScript(1)}); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("publish of an existing toll script: %v", err)
	}
	if _, err := h.store.PublishItems(owner, pool, [][]byte{tollScript(2), tollScript(2)}); !errors.Is(err, ErrTollScriptInvalid) {
		t.Fatalf("publish of a repeated toll script: %v", err)
	}
	if items, err := h.store.countItems(pool); err != nil || items != 1 {
		t.Fatalf("pool after refused publishes: items=%d err=%v", items, err)
	}
	if _, err := h.store.PublishItems(owner, pool, [][]byte{tollScript(2)}); err != nil {
		t.Fatalf("publish of a new toll script: %v", err)
	}
}

// TestTollQuotesNeverShareScript drains every quote a pool can give after
// duplicate scripts were offered at attach and at later publishes. Item order
// is random, so the whole pool is drained and every script compared.
func TestTollQuotesNeverShareScript(t *testing.T) {
	h := newHarness(t, Options{TollQuotesPerMinute: 1000, TollQuotesPerIPPerMinute: 1000})
	owner := testOwner(t)
	pool := newPool(t, h.store, owner)
	if _, err := h.store.PublishItems(owner, pool, [][]byte{tollScript(1), tollScript(1)}); err != nil {
		t.Fatal(err)
	}
	view, _, err := h.store.Create(owner, QueueOptions{
		Mode: ptr(ModePaid), TollSats: ptr(uint64(25)), TollPoolID: ptr(pool),
	})
	if err != nil {
		// The duplicate refused the attach; attach a fresh pool instead.
		pool = newPool(t, h.store, owner)
		if _, err := h.store.PublishItems(owner, pool, [][]byte{tollScript(1)}); err != nil {
			t.Fatal(err)
		}
		view, _, err = h.store.Create(owner, QueueOptions{
			Mode: ptr(ModePaid), TollSats: ptr(uint64(25)), TollPoolID: ptr(pool),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Later publishes to the attached pool; refusals are asserted elsewhere.
	_, _ = h.store.PublishItems(owner, pool, [][]byte{tollScript(1)})
	_, _ = h.store.PublishItems(owner, pool, [][]byte{tollScript(2), tollScript(2)})
	_, _ = h.store.PublishItems(owner, pool, [][]byte{tollScript(2)})
	seen := map[string]bool{}
	for i := 0; ; i++ {
		quote, err := h.store.Quote(view.ID, fmt.Sprintf("client-%d", i))
		if errors.Is(err, ErrTollPoolEmpty) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if seen[string(quote.Script)] {
			t.Fatalf("quote %d handed out script %x again", i, quote.Script)
		}
		seen[string(quote.Script)] = true
	}
	if len(seen) != 2 {
		t.Fatalf("distinct scripts quoted = %d, want 2", len(seen))
	}
}

package capbox

import (
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
)

// Both deletes read the same retired bindings before either writes; the
// second write finds them gone and must not take them off the count again.
func TestConcurrentSweepAndPurgeCountEachBindingOnce(t *testing.T) {
	h := newHarness(t, Options{TollQuoteTTL: time.Minute, TollQuotesPerMinute: 100})
	owner := testOwner(t)
	view, _ := paidTollQueue(t, h, owner, tollItem(1), tollItem(2))
	for _, client := range []string{"a", "b"} {
		if _, err := h.store.Quote(view.ID, client); err != nil {
			t.Fatal(err)
		}
	}
	assertBindingCount(t, h.store, 2)

	keys, err := h.store.dueTollIndexKeys(tollDueRange(h.clock.Now().Add(time.Hour).Unix()), tollSweepLimit)
	if err != nil || len(keys) != 2 {
		t.Fatalf("due keys = %d, err %v", len(keys), err)
	}
	purge := new(leveldb.Batch)
	indexed, err := h.store.deleteTollQuotePrefix(purge, view.ID)
	if err != nil || len(indexed) != 2 {
		t.Fatalf("purge indexed = %d, err %v", len(indexed), err)
	}
	if err := h.store.writeBindingDeletes(tollDueBatch(keys), keys); err != nil {
		t.Fatal(err)
	}
	if err := h.store.writeBindingDeletes(purge, indexed); err != nil {
		t.Fatal(err)
	}
	assertBindingCount(t, h.store, 0)
}

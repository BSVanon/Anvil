package capbox

import (
	"errors"
	"fmt"
	"testing"
)

func TestTollQuoteLimiterMemoryIsBounded(t *testing.T) {
	h := newHarness(t, Options{
		TollQuotesPerMinute:      tollClientLimiterCapacity + 2,
		TollQuotesPerIPPerMinute: tollClientLimiterCapacity + 2,
	})
	for i := 0; i < 1_000_000; i++ {
		if _, err := h.store.Quote("missing", fmt.Sprintf("client-%d", i)); !errors.Is(err, ErrRefused) {
			t.Fatalf("missing queue %d: %v", i, err)
		}
	}
	if got := len(h.store.tolls.ip.buckets); got != 0 {
		t.Fatalf("missing queues allocated %d client buckets", got)
	}
	if got := len(h.store.tolls.queue.buckets); got != 0 {
		t.Fatalf("missing queues allocated %d queue buckets", got)
	}

	view, _, err := h.store.Create(testOwner(t), QueueOptions{Mode: ptr(ModePaid)})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < tollClientLimiterCapacity; i++ {
		if _, err := h.store.Quote(view.ID, fmt.Sprintf("live-%d", i)); err != nil {
			t.Fatalf("quote %d: %v", i, err)
		}
	}
	if _, err := h.store.Quote(view.ID, "over-capacity"); !errors.Is(err, ErrQuoteLimited) {
		t.Fatalf("new client at capacity: %v", err)
	}
	if got := len(h.store.tolls.ip.buckets); got != tollClientLimiterCapacity {
		t.Fatalf("client buckets = %d, want %d", got, tollClientLimiterCapacity)
	}
	if h.store.tolls.queue.maxBuckets != tollQueueLimiterCapacity ||
		h.store.tolls.ip.maxBuckets != tollClientLimiterCapacity {
		t.Fatalf("toll limiter capacities changed: queue=%d client=%d",
			h.store.tolls.queue.maxBuckets, h.store.tolls.ip.maxBuckets)
	}
}

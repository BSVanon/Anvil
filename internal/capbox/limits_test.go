package capbox

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRateLimitOnlyAfterSecretCheck(t *testing.T) {
	h := newHarness(t, Options{BoxRatePerMinute: 2})
	owner := testOwner(t)
	view, secret := h.create(t, owner, QueueOptions{})
	for i := 0; i < 2; i++ {
		if err := h.send(view.ID, secret, "x"); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	if err := h.send(view.ID, secret, "x"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("over rate: %v", err)
	}
	// A wrong secret on a limited box gets the plain refusal: the limit is
	// reported only to a holder of the secret.
	if err := h.send(view.ID, "wrong", "x"); err != ErrRefused {
		t.Fatalf("wrong secret on limited box: %v", err)
	}
	// Another queue's limit is its own.
	other, otherSecret := h.create(t, owner, QueueOptions{})
	if err := h.send(other.ID, otherSecret, "x"); err != nil {
		t.Fatalf("other queue: %v", err)
	}
	h.clock.Advance(30 * time.Second)
	if err := h.send(view.ID, secret, "x"); err != nil {
		t.Fatalf("after refill: %v", err)
	}
}

func TestQueueQuotaOnlyAfterSecretCheck(t *testing.T) {
	h := newHarness(t, Options{BoxMaxMessages: 2, BoxMaxBytes: 10})
	owner := testOwner(t)
	view, secret := h.create(t, owner, QueueOptions{})
	if err := h.send(view.ID, secret, "abcd"); err != nil {
		t.Fatal(err)
	}
	if err := h.send(view.ID, secret, "abcdefgh"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("over bytes: %v", err)
	}
	if err := h.send(view.ID, secret, "ab"); err != nil {
		t.Fatal(err)
	}
	if err := h.send(view.ID, secret, "a"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("over messages: %v", err)
	}
	if err := h.send(view.ID, "wrong", "a"); err != ErrRefused {
		t.Fatalf("wrong secret on a full queue: %v", err)
	}
	// A full queue does not affect another queue of the same owner.
	other, otherSecret := h.create(t, owner, QueueOptions{})
	if err := h.send(other.ID, otherSecret, "a"); err != nil {
		t.Fatalf("other queue: %v", err)
	}
	// Acknowledging frees the queue.
	h.sink.clear(Sender(view.ID), owner)
	if err := h.send(view.ID, secret, "a"); err != nil {
		t.Fatalf("after ack: %v", err)
	}
	// A messagebox quota answers as a full queue.
	h.sink.fullErr = ErrSinkFull
	if err := h.send(other.ID, otherSecret, "a"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("sink full: %v", err)
	}
}

func TestOwnerByteQuota(t *testing.T) {
	h := newHarness(t, Options{OwnerMaxBytes: 10, BoxMaxBytes: 1 << 20})
	owner := testOwner(t)
	a, aSecret := h.create(t, owner, QueueOptions{})
	b, bSecret := h.create(t, owner, QueueOptions{})
	if err := h.send(a.ID, aSecret, "123456"); err != nil {
		t.Fatal(err)
	}
	if err := h.send(b.ID, bSecret, "12345"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("over owner bytes: %v", err)
	}
	if err := h.send(b.ID, bSecret, "1234"); err != nil {
		t.Fatalf("at owner bytes: %v", err)
	}
	// A revoked queue still holding messages keeps counting.
	if err := h.store.Revoke(owner, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.send(b.ID, bSecret, "1"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("revoked queue's bytes not counted: %v", err)
	}
	h.sink.clear(Sender(a.ID), owner)
	if err := h.send(b.ID, bSecret, "1"); err != nil {
		t.Fatalf("after the revoked queue drained: %v", err)
	}
}

func TestBoxCountLimitAndPurge(t *testing.T) {
	h := newHarness(t, Options{MaxBoxesPerOwner: 2})
	owner := testOwner(t)
	a, aSecret := h.create(t, owner, QueueOptions{})
	h.create(t, owner, QueueOptions{})
	if _, _, err := h.store.Create(owner, QueueOptions{}); !errors.Is(err, ErrBoxLimit) {
		t.Fatalf("third box: %v", err)
	}
	if _, _, err := h.store.Create(testOwner(t), QueueOptions{}); err != nil {
		t.Fatalf("another owner's box: %v", err)
	}
	if err := h.send(a.ID, aSecret, "held"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Revoke(owner, a.ID); err != nil {
		t.Fatal(err)
	}
	// Revoked but still holding a message: it still counts.
	if _, _, err := h.store.Create(owner, QueueOptions{}); !errors.Is(err, ErrBoxLimit) {
		t.Fatalf("revoked box holding messages not counted: %v", err)
	}
	list, err := h.store.List(owner)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	h.sink.clear(Sender(a.ID), owner)
	if _, _, err := h.store.Create(owner, QueueOptions{}); err != nil {
		t.Fatalf("after drain: %v", err)
	}
	if _, ok, _ := h.store.getRecord(a.ID); ok {
		t.Fatal("drained revoked record not purged")
	}
	for _, kv := range h.dumpDB(t) {
		if strings.Contains(string(kv[0]), a.ID) {
			t.Fatalf("purged box left key %q", kv[0])
		}
	}
}

func TestSendWithoutSinkIsUnavailable(t *testing.T) {
	h := newHarness(t, Options{})
	view, secret := h.create(t, testOwner(t), QueueOptions{})
	h.store.sink.Store(nil)
	if err := h.send(view.ID, secret, "x"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no sink: %v", err)
	}
	if err := h.send(view.ID, "wrong", "x"); err != ErrRefused {
		t.Fatalf("no sink, wrong secret: %v", err)
	}
}

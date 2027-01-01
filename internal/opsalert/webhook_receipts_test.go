package opsalert

import (
	"context"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

type listingStore struct{ *fakeDeliveryStore }

func (s listingStore) DeliveryReceipts(id string) []DeliveryReceipt {
	var receipts []DeliveryReceipt
	for _, rec := range s.receipts {
		if id == "" || rec.id == id {
			receipts = append(receipts, DeliveryReceipt{ID: rec.id, Key: rec.key, Status: rec.status, Epoch: rec.epoch})
		}
	}
	return receipts
}

func TestWatchRecoversUnreadReceiptAfterCap(t *testing.T) {
	fake, clk := install(t), newClock()
	store := listingStore{newFakeDeliveryStore()}
	n := watchNotifier(clk, store, t.Logf)
	rows := warningRows("20.old", maxPostsPerPass+1)
	vanished := keyedWarning("30.durable", 1)
	receiptKey := [2]string{vanished.ID, subjA}
	store.receipts[receiptKey] = deliveryReceipt{vanished.ID, subjA, doctor.StatusWarn, 1}

	watchPass(n, append(slices.Clone(rows), vanished)...)
	assertPassPosts(t, clk.Now(), posted(t, fake), rows[:maxPostsPerPass]...)
	if count := store.readCount[receiptKey]; count != 0 {
		t.Fatalf("receipt already read %d times", count)
	}
	clk.advance(n.cfg.MinInterval)
	watchPass(n, rows...)
	assertPassPosts(t, clk.Now(), posted(t, fake)[maxPostsPerPass:], rows[maxPostsPerPass], row(vanished.ID, doctor.StatusOK))
	if rec := store.receipts[receiptKey]; rec.status != doctor.StatusOK || rec.epoch != 1 {
		t.Fatal("recovery receipt did not replace the warning")
	}
}

func TestWatchRecoversUnreadReceiptBeforeResume(t *testing.T) {
	fake, clk := install(t), newClock()
	store := listingStore{newFakeDeliveryStore()}
	n := watchNotifier(clk, store, t.Logf)
	old := warningRows("20.old", maxPostsPerPass+1)
	watchPass(n, old...)
	assertPassPosts(t, clk.Now(), posted(t, fake), old[:maxPostsPerPass]...)

	vanished := keyedWarning("00.durable", 1)
	receiptKey := [2]string{vanished.ID, subjA}
	store.receipts[receiptKey] = deliveryReceipt{vanished.ID, subjA, doctor.StatusWarn, 1}
	added := warningRows("30.new", maxPostsPerPass)
	rows := append(slices.Clone(old), added...)
	clk.advance(n.cfg.MinInterval)
	watchPass(n, append(slices.Clone(rows), vanished)...)
	want := append(slices.Clone(old[maxPostsPerPass:]), added[:maxPostsPerPass-1]...)
	assertPassPosts(t, clk.Now(), posted(t, fake)[maxPostsPerPass:], want...)
	if count := store.readCount[receiptKey]; count != 0 {
		t.Fatalf("receipt already read %d times", count)
	}

	clk.advance(n.cfg.MinInterval)
	watchPass(n, rows...)
	assertPassPosts(t, clk.Now(), posted(t, fake)[2*maxPostsPerPass:], added[maxPostsPerPass-1], row(vanished.ID, doctor.StatusOK))
}

func TestWatchReceiptRecoveryMatchesSubjectAndRequiresCompletedReport(t *testing.T) {
	fake, clk := install(t), newClock()
	store := listingStore{newFakeDeliveryStore()}
	n := watchNotifier(clk, store, t.Logf)
	for _, key := range []string{subjA, subjB} {
		store.receipts[[2]string{watchID, key}] = deliveryReceipt{watchID, key, doctor.StatusWarn, 1}
	}
	watchPass(n)
	assertPassPosts(t, clk.Now(), posted(t, fake))
	unavailable := watchRow(subjB, doctor.StatusSkipped, 1)
	watchPass(n, unavailable)
	assertPassPosts(t, clk.Now(), posted(t, fake), row(watchID, doctor.StatusOK))
	if rec := store.receipts[[2]string{watchID, subjB}]; rec.status != doctor.StatusWarn {
		t.Fatal("present but unavailable subject recovered")
	}
}

func TestWatchRecoversListedReceiptAfterInitialReadMiss(t *testing.T) {
	fake, clk := install(t), newClock()
	store := listingStore{newFakeDeliveryStore()}
	store.readError = true
	n := watchNotifier(clk, store, t.Logf)
	rows := warningRows("20.old", maxPostsPerPass)
	vanished := keyedWarning("30.durable", 1)
	receiptKey := [2]string{vanished.ID, subjA}
	store.receipts[receiptKey] = deliveryReceipt{vanished.ID, subjA, doctor.StatusWarn, 1}

	watchPass(n, append(slices.Clone(rows), vanished)...)
	assertPassPosts(t, clk.Now(), posted(t, fake), rows...)
	if count := store.readCount[receiptKey]; count != 1 {
		t.Fatalf("receipt lookup count = %d, want one failed read", count)
	}
	clk.advance(n.cfg.MinInterval)
	watchPass(n, rows...)
	assertPassPosts(t, clk.Now(), posted(t, fake)[maxPostsPerPass:], row(vanished.ID, doctor.StatusOK))
}

func TestWatchConfigStableSubject(t *testing.T) {
	for _, delivered := range []bool{false, true} {
		fake, clk := install(t), newClock()
		store := newFakeDeliveryStore()
		n := watchNotifier(clk, store, t.Logf)
		const id = "watch.site_config"
		current := watchRow(subjA, doctor.StatusSkipped, 7)
		current.ID = id
		if delivered {
			store.writeErr = context.Canceled
			fail := current
			fail.Status = doctor.StatusFail
			watchPass(n, fail)
			assertPassPosts(t, clk.Now(), posted(t, fake), fail)
		}
		initial := len(posted(t, fake))
		watchPass(n, current)
		assertPassPosts(t, clk.Now(), posted(t, fake)[initial:])
		clk.advance(n.cfg.MinInterval)
		current.Status = doctor.StatusOK
		watchPass(n, current)
		if delivered {
			assertPassPosts(t, clk.Now(), posted(t, fake)[initial:], current)
		} else {
			assertPassPosts(t, clk.Now(), posted(t, fake)[initial:])
		}
	}
}

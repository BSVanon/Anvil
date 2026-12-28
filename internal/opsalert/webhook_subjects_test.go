package opsalert

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

const (
	watchID = "watch.site_version"
	subjA   = "0123456789abcdef"
	subjB   = "123456789abcdef0"
)

func watchRow(key string, status doctor.Status, epoch uint64) doctor.Result {
	r := row(watchID, status)
	r.Fields = map[string]any{"alert_key": key, "alert_epoch": epoch, "host": "private.example"}
	return r
}

type deliveryReceipt struct {
	id, key string
	status  doctor.Status
	epoch   uint64
}

type fakeDeliveryStore struct {
	receipts  map[[2]string]deliveryReceipt
	attempts  []deliveryReceipt
	readCount map[[2]string]int
	readError bool
	writeErr  error
}

func newFakeDeliveryStore() *fakeDeliveryStore {
	return &fakeDeliveryStore{receipts: make(map[[2]string]deliveryReceipt), readCount: make(map[[2]string]int)}
}

func (s *fakeDeliveryStore) Delivered(id, key string) (doctor.Status, uint64, bool) {
	index := [2]string{id, key}
	s.readCount[index]++
	if s.readError {
		// Simulate a read that produced data before failing. Its fields are
		// unusable because the read did not complete successfully.
		return doctor.StatusWarn, 99, false
	}
	rec, ok := s.receipts[index]
	return rec.status, rec.epoch, ok
}

func (s *fakeDeliveryStore) MarkDelivered(id, key string, status doctor.Status, epoch uint64) error {
	rec := deliveryReceipt{id, key, status, epoch}
	s.attempts = append(s.attempts, rec)
	if s.writeErr != nil {
		return s.writeErr
	}
	s.receipts[[2]string{id, key}] = rec
	return nil
}

func watchNotifier(clk *clock, store DeliveryStore, logf func(string, ...any)) *Notifier {
	return New(Config{WebhookURL: webhookURL}, nil, WithClock(clk.Now), WithDeliveryStore(store), WithLogf(logf))
}

func watchPass(n *Notifier, rows ...doctor.Result) {
	n.evaluate(context.Background(), rows)
}

func assertWatchPosts(t *testing.T, fake *fakeNetwork, statuses ...doctor.Status) {
	t.Helper()
	got := posted(t, fake)
	if len(got) != len(statuses) {
		t.Fatalf("got %d POSTs, want %d: %+v", len(got), len(statuses), got)
	}
	for i, status := range statuses {
		if got[i].Row != watchID || got[i].Status != string(status) {
			t.Fatalf("POST %d = %+v, want %s %s", i, got[i], watchID, status)
		}
	}
}

func TestWatchSubjectsNotifyIndependently(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "")
	warn, ok := doctor.StatusWarn, doctor.StatusOK
	watchPass(n, watchRow(subjA, warn, 1))
	watchPass(n, watchRow(subjA, warn, 1), watchRow(subjB, warn, 1))
	assertWatchPosts(t, fake, warn, warn)
	const body = `{"row":"watch.site_version","status":"warn","summary":"check needs attention","at":"2026-12-22T10:00:00Z"}`
	for _, post := range fake.seen() {
		if post.body != body {
			t.Fatalf("body = %s, want %s", post.body, body)
		}
	}
	clk.advance(AlertMinInterval)
	watchPass(n, watchRow(subjA, ok, 1), watchRow(subjB, warn, 1))
	assertWatchPosts(t, fake, warn, warn, ok)
	watchPass(n, watchRow(subjA, ok, 1), watchRow(subjB, warn, 2))
	assertWatchPosts(t, fake, warn, warn, ok, warn)
}

func TestWatchEpochCoalescesAndRecordsRecovery(t *testing.T) {
	fake, clk, store := install(t), newClock(), newFakeDeliveryStore()
	n := watchNotifier(clk, store, t.Logf)
	warn, ok := doctor.StatusWarn, doctor.StatusOK
	watchPass(n, watchRow(subjA, warn, 1))
	watchPass(n, watchRow(subjA, warn, 1))
	watchPass(n, watchRow(subjA, warn, 2))
	watchPass(n, watchRow(subjA, warn, 3))
	assertWatchPosts(t, fake, warn)
	clk.advance(AlertMinInterval)
	watchPass(n, watchRow(subjA, warn, 2), watchRow(subjA, warn, 3))
	assertWatchPosts(t, fake, warn, warn)
	clk.advance(AlertMinInterval)
	watchPass(n, watchRow(subjA, ok, 3))
	watchPass(n, watchRow(subjA, ok, 4))
	assertWatchPosts(t, fake, warn, warn, ok)
	want := []deliveryReceipt{{watchID, subjA, warn, 1}, {watchID, subjA, warn, 3}, {watchID, subjA, ok, 3}}
	if !reflect.DeepEqual(store.attempts, want) || store.readCount[[2]string{watchID, subjA}] != 1 {
		t.Fatalf("marks = %+v, reads = %+v, want %+v and one read", store.attempts, store.readCount, want)
	}
}

func TestWatchPostRetriesBeforeRecordingDelivery(t *testing.T) {
	fake, clk, store := install(t), newClock(), newFakeDeliveryStore()
	n := watchNotifier(clk, store, t.Logf)
	warn := doctor.StatusWarn
	w := watchRow(subjA, warn, 12)
	fake.answer = func(*http.Request) (*http.Response, error) {
		return reply(http.StatusBadGateway, ""), nil
	}
	watchPass(n, w)
	clk.advance(AlertMinInterval - time.Second)
	watchPass(n, w)
	assertWatchPosts(t, fake, warn)
	if len(store.attempts) != 0 {
		t.Fatalf("failed POST marked delivery: %+v", store.attempts)
	}
	fake.answer = func(*http.Request) (*http.Response, error) {
		if len(store.attempts) != 0 {
			t.Fatalf("delivery marked before POST: %+v", store.attempts)
		}
		return reply(http.StatusNoContent, ""), nil
	}
	clk.advance(time.Second)
	watchPass(n, w)
	assertWatchPosts(t, fake, warn, warn)
	want := deliveryReceipt{watchID, subjA, warn, 12}
	if got := store.receipts[[2]string{watchID, subjA}]; got != want {
		t.Fatalf("record = %+v, want %+v", got, want)
	}
}

func TestWatchRestartUsesDurableDelivery(t *testing.T) {
	fake, clk, store := install(t), newClock(), newFakeDeliveryStore()
	warn, ok := doctor.StatusWarn, doctor.StatusOK
	start := func() *Notifier { return watchNotifier(clk, store, t.Logf) }
	watchPass(start(), watchRow(subjA, warn, 1))
	watchPass(start(), watchRow(subjA, warn, 1)) // same record
	assertWatchPosts(t, fake, warn)
	watchPass(start(), watchRow(subjA, warn, 2)) // newer epoch
	watchPass(start(), watchRow(subjA, ok, 2))   // changed status
	assertWatchPosts(t, fake, warn, warn, ok)
	n := watchNotifier(clk, nil, t.Logf)
	watchPass(n, watchRow(subjB, warn, 1))
	watchPass(n, watchRow(subjB, warn, 1))
	assertWatchPosts(t, fake, warn, warn, ok, warn)
}

func TestWatchPassCapDefersRemainingSubjects(t *testing.T) {
	fake, clk, store := install(t), newClock(), newFakeDeliveryStore()
	n := watchNotifier(clk, store, t.Logf)
	var rows []doctor.Result
	for i := 0; i < 25; i++ {
		rows = append(rows, watchRow(fmt.Sprintf("%016x", i), doctor.StatusWarn, 1))
	}
	watchPass(n, rows...)
	if len(fake.seen()) != 20 || len(store.receipts) != 20 {
		t.Fatalf("first pass posted %d and recorded %d", len(fake.seen()), len(store.receipts))
	}
	watchPass(n, rows...)
	watchPass(n, rows...)
	if len(fake.seen()) != 25 || len(store.receipts) != 25 {
		t.Fatalf("three passes posted %d and recorded %d", len(fake.seen()), len(store.receipts))
	}
}

func TestWatchPersistenceFailureAcrossTheHold(t *testing.T) {
	fake, clk, store := install(t), newClock(), newFakeDeliveryStore()
	store.writeErr = errors.New("private disk diagnostic")
	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	start := func() *Notifier { return watchNotifier(clk, store, logf) }
	warn := doctor.StatusWarn
	w := watchRow(subjA, warn, 5)
	n := start()
	watchPass(n, w)
	clk.advance(30 * time.Hour)
	watchPass(n, w)
	assertWatchPosts(t, fake, warn)
	if len(store.receipts) != 0 || len(store.attempts) != 1 ||
		!reflect.DeepEqual(logs, []string{"ops: alert webhook delivery_unwritten"}) {
		t.Fatalf("after failed store write: persisted=%+v attempts=%+v logs=%v", store.receipts, store.attempts, logs)
	}
	store.writeErr = nil
	watchPass(start(), w) // disk has no delivery, so send again and persist
	watchPass(start(), w) // now restart with the record
	assertWatchPosts(t, fake, warn, warn)
	store.readError = true
	watchPass(start(), w) // failed read returned ok=false, even though it supplied data
	assertWatchPosts(t, fake, warn, warn, warn)
	if got := store.receipts[[2]string{watchID, subjA}]; got != (deliveryReceipt{watchID, subjA, warn, 5}) {
		t.Fatalf("persisted record = %+v, want the successful send", got)
	}
}

func TestWatchPassCapResumesWithWaitingSubjects(t *testing.T) {
	fake, clk, store := install(t), newClock(), newFakeDeliveryStore()
	n := watchNotifier(clk, store, t.Logf)
	var rows []doctor.Result
	for i := 0; i < 25; i++ {
		rows = append(rows, watchRow(fmt.Sprintf("%016x", i), doctor.StatusWarn, 1))
	}
	watchPass(n, rows...)
	if len(fake.seen()) != 20 || len(store.attempts) != 20 {
		t.Fatalf("first pass posted %d and recorded %d", len(fake.seen()), len(store.attempts))
	}
	for i, receipt := range store.attempts {
		if want := fmt.Sprintf("%016x", i); receipt.key != want {
			t.Fatalf("first pass receipt %d = %s, want %s", i, receipt.key, want)
		}
	}

	clk.advance(n.cfg.MinInterval)
	for i := range rows {
		rows[i].Fields["alert_epoch"] = uint64(2)
	}
	watchPass(n, rows...)
	if len(fake.seen()) != 40 || len(store.attempts) != 40 {
		t.Fatalf("two passes posted %d and recorded %d", len(fake.seen()), len(store.attempts))
	}
	for i, receipt := range store.attempts[20:] {
		if want := fmt.Sprintf("%016x", (20+i)%25); receipt.key != want || receipt.epoch != 2 {
			t.Fatalf("second pass receipt %d = %+v, want key %s at epoch 2", i, receipt, want)
		}
	}
}

type deliveryStoreWithReadRecovery struct{ *fakeDeliveryStore }

func (s deliveryStoreWithReadRecovery) MarkDelivered(id, key string, status doctor.Status, epoch uint64) error {
	if err := s.fakeDeliveryStore.MarkDelivered(id, key, status, epoch); err != nil {
		return err
	}
	s.readError = false
	return nil
}

func TestWatchUncappedPassReadsAfterEarlierPost(t *testing.T) {
	fake, clk := install(t), newClock()
	store := deliveryStoreWithReadRecovery{newFakeDeliveryStore()}
	warn := doctor.StatusWarn
	store.receipts[[2]string{watchID, subjB}] = deliveryReceipt{watchID, subjB, warn, 1}
	store.readError = true
	n := watchNotifier(clk, store, t.Logf)
	var rows []doctor.Result
	for i := 0; i < maxPostsPerPass; i++ {
		rows = append(rows, row(fmt.Sprintf("legacy.%02d", i), doctor.StatusOK))
	}
	watchPass(n, append(rows, watchRow(subjA, warn, 1), watchRow(subjB, warn, 1))...)
	assertWatchPosts(t, fake, warn)
	want := []deliveryReceipt{{watchID, subjA, warn, 1}}
	if !slices.Equal(store.attempts, want) ||
		store.readCount[[2]string{watchID, subjA}] != 1 || store.readCount[[2]string{watchID, subjB}] != 1 {
		t.Fatalf("marks = %+v, reads = %+v, want only first delivery and one read per key", store.attempts, store.readCount)
	}
}

func TestWatchCappedPassLeavesTailReceiptUnread(t *testing.T) {
	fake, clk, store := install(t), newClock(), newFakeDeliveryStore()
	warn := doctor.StatusWarn
	store.receipts[[2]string{watchID, subjA}] = deliveryReceipt{watchID, subjA, warn, 1}
	n := watchNotifier(clk, store, t.Logf)
	var rows []doctor.Result
	for i := 0; i <= maxPostsPerPass; i++ {
		rows = append(rows, row(fmt.Sprintf("legacy.%02d", i), warn))
	}
	watchPass(n, append(rows, watchRow(subjA, warn, 1))...)
	first := posted(t, fake)
	if len(first) != maxPostsPerPass {
		t.Fatalf("first pass posted %d, want %d", len(first), maxPostsPerPass)
	}
	for i, p := range first {
		if p.Row != rows[i].ID || p.Status != string(warn) {
			t.Fatalf("first pass POST %d = %+v, want %s warn", i, p, rows[i].ID)
		}
	}

	clk.advance(n.cfg.MinInterval)
	watchPass(n, rows...)
	second := posted(t, fake)[len(first):]
	if len(second) != 1 || second[0].Row != rows[maxPostsPerPass].ID || second[0].Status != string(warn) {
		t.Fatalf("second pass POSTs = %+v, want only the final unkeyed warning", second)
	}
	if len(store.readCount) != 0 || len(store.attempts) != 0 || n.rows[(subject{watchID, subjA}).stateKey()] != nil {
		t.Fatalf("keyed tail touched: reads = %+v, marks = %+v", store.readCount, store.attempts)
	}
}

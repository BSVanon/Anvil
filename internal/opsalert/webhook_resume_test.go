package opsalert

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func keyedWarning(id string, epoch uint64) doctor.Result {
	r := watchRow(subjA, doctor.StatusWarn, epoch)
	r.ID = id
	return r
}

func warningRows(prefix string, count int) []doctor.Result {
	rows := make([]doctor.Result, count)
	for i := range rows {
		rows[i] = row(fmt.Sprintf("%s.%02d", prefix, i), doctor.StatusWarn)
	}
	return rows
}

func assertPassPosts(t *testing.T, now time.Time, got []alertBody, rows ...doctor.Result) {
	t.Helper()
	want := make([]alertBody, len(rows))
	for i, r := range rows {
		want[i] = alertBody{
			Row: r.ID, Status: string(r.Status), Summary: summaryFor(r.Status), At: now.UTC().Format(time.RFC3339),
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("POSTs = %+v, want %+v", got, want)
	}
}

type repeatReadStore struct {
	*fakeDeliveryStore
	failSecond bool
}

func (s repeatReadStore) Delivered(id, key string) (doctor.Status, uint64, bool) {
	status, epoch, ok := s.fakeDeliveryStore.Delivered(id, key)
	if s.failSecond && id == "00.durable" && s.readCount[[2]string{id, key}] == 2 {
		return "", 0, false
	}
	return status, epoch, ok
}

func TestWatchUncappedPassReadsReceiptsOnce(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failSecond bool
	}{{"stable", false}, {"second_read_fails", true}} {
		t.Run(tc.name, func(t *testing.T) {
			fake, clk := install(t), newClock()
			store := repeatReadStore{newFakeDeliveryStore(), tc.failSecond}
			n := watchNotifier(clk, store, t.Logf)
			watchPass(n, keyedWarning("20.active", 1))
			clk.advance(n.cfg.MinInterval)

			want := append(warningRows("10.new", 17), keyedWarning("20.active", 2))
			rows := slices.Clone(want)
			for _, id := range []string{"00.durable", "30.new", "40.tail"} {
				store.receipts[[2]string{id, subjA}] = deliveryReceipt{id, subjA, doctor.StatusWarn, 1}
				rows = append(rows, keyedWarning(id, 1))
			}
			watchPass(n, rows...)
			assertPassPosts(t, clk.Now(), posted(t, fake)[1:], want...)
			for _, id := range []string{"00.durable", "20.active", "30.new", "40.tail"} {
				if count := store.readCount[[2]string{id, subjA}]; count != 1 {
					t.Errorf("%s receipt read %d times, want once", id, count)
				}
			}
		})
	}
}

func TestWatchCappedPassKeepsSettledPrefixForRecovery(t *testing.T) {
	fake, clk, store := install(t), newClock(), newFakeDeliveryStore()
	n := watchNotifier(clk, store, t.Logf)
	watchPass(n, keyedWarning("20.active", 1))
	clk.advance(n.cfg.MinInterval)

	active := keyedWarning("20.active", 2)
	deferred := keyedWarning("30.new", 1)
	prefix := keyedWarning("00.durable", 1)
	store.receipts[[2]string{prefix.ID, subjA}] = deliveryReceipt{prefix.ID, subjA, doctor.StatusWarn, 1}
	rows := append(warningRows("10.new", 19), active, deferred)
	watchPass(n, append(slices.Clone(rows), prefix)...)
	first := posted(t, fake)

	watchPass(n, rows...)
	second := posted(t, fake)[len(first):]
	// The resumed pass may wrap to the recovery after posting the deferred warning.
	slices.SortFunc(second, func(a, b alertBody) int { return cmp.Compare(a.Row, b.Row) })
	assertPassPosts(t, clk.Now(), second, row(prefix.ID, doctor.StatusOK), deferred)
	assertPassPosts(t, clk.Now(), first[1:], rows[:maxPostsPerPass]...)
	if count := store.readCount[[2]string{prefix.ID, subjA}]; count != 1 {
		t.Fatalf("settled prefix receipt read %d times, want once", count)
	}
}

func TestWatchPassResumesAtSuccessorOfMissingSubject(t *testing.T) {
	fake, clk, store := install(t), newClock(), newFakeDeliveryStore()
	n := watchNotifier(clk, store, t.Logf)
	rows := warningRows("20.old", maxPostsPerPass+1)
	watchPass(n, rows...)
	assertPassPosts(t, clk.Now(), posted(t, fake), rows[:maxPostsPerPass]...)

	before := row("10.before", doctor.StatusWarn)
	after := row("30.after", doctor.StatusWarn)
	watchPass(n, append(rows[:maxPostsPerPass:maxPostsPerPass], before, after)...)
	assertPassPosts(t, clk.Now(), posted(t, fake)[maxPostsPerPass:], after, before)
}

type tracingDeliveryStore struct {
	*fakeDeliveryStore
	trace *[]string
}

func (s tracingDeliveryStore) Delivered(id, key string) (doctor.Status, uint64, bool) {
	*s.trace = append(*s.trace, "read "+id)
	return s.fakeDeliveryStore.Delivered(id, key)
}

func TestWatchUncappedPassUsesSortedDeliveryOrder(t *testing.T) {
	for _, tc := range []struct {
		name  string
		prime bool
	}{{"unset", false}, {"cleared", true}} {
		t.Run(tc.name, func(t *testing.T) {
			fake, clk := install(t), newClock()
			var trace []string
			store := tracingDeliveryStore{newFakeDeliveryStore(), &trace}
			n := watchNotifier(clk, store, t.Logf)
			var rows []doctor.Result
			if tc.prime {
				rows = warningRows("20.cap", maxPostsPerPass+1)
				watchPass(n, rows...)
				assertPassPosts(t, clk.Now(), posted(t, fake), rows[:maxPostsPerPass]...)
				watchPass(n, rows...)
				assertPassPosts(t, clk.Now(), posted(t, fake)[maxPostsPerPass:], rows[maxPostsPerPass:]...)
			}
			start := len(fake.seen())
			fake.answer = func(*http.Request) (*http.Response, error) {
				var body alertBody
				requests := fake.seen()
				if err := json.Unmarshal([]byte(requests[len(requests)-1].body), &body); err != nil {
					return nil, err
				}
				trace = append(trace, "POST "+body.Row)
				return reply(http.StatusOK, ""), nil
			}
			first := keyedWarning("00.first", 1)
			settled := keyedWarning("01.settled", 1)
			last := keyedWarning("99.last", 1)
			store.receipts[[2]string{settled.ID, subjA}] = deliveryReceipt{settled.ID, subjA, doctor.StatusWarn, 1}
			watchPass(n, append(rows, last, settled, first)...)
			assertPassPosts(t, clk.Now(), posted(t, fake)[start:], first, last)
			want := []string{"read 00.first", "POST 00.first", "read 01.settled", "read 99.last", "POST 99.last"}
			if !slices.Equal(trace, want) {
				t.Fatalf("delivery trace = %q, want %q", trace, want)
			}
		})
	}
}

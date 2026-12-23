package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/nodepost"
)

// A manual withdrawal whose fee input alone a competitor spends six deep is
// lost. Startup and the ten-minute recovery skip it, and repeating the same
// request gets the fixed 409 ERR_ADVERT_WITHDRAWAL_LOST, never 202 forever.
func TestLostManualWithdrawalStopsRecovery(t *testing.T) {
	r := newRemovalOrder(t, mixedNames, true, false, orderT1)
	r.settle(r.mint)
	if err := r.a.retryDelivery(t.Context(), r.f.eng, nil, newFederationTestLogger()); err != nil || r.parentJournaled() {
		t.Fatalf("fixture: the mint did not finish: %v", err)
	}
	w := r.manualOrder(t)
	code, body := r.revokeOutput0(t)
	var manual nodepost.Entry
	for _, e := range r.entries() {
		if e.Kind == nodepost.ManualWithdrawal {
			manual = e
		}
	}
	if pendingAdvertID(t, code, []byte(body)) != manual.Original.TxID || len(manual.Original.Funding) != 2 {
		t.Fatalf("fixture manual withdrawal: %d %s, %+v", code, body, manual.Original.Funding)
	}
	fee := manual.Original.Funding[slices.IndexFunc(manual.Original.Funding, func(c string) bool { return c != r.outpoint(0) })]
	r.competeCoin(fee)
	if entries := r.entries(); len(entries) != 1 || !entries[0].Lost() {
		t.Fatalf("fixture: the manual withdrawal is not lost: %+v", entries)
	}

	var keyed int
	retry := r.f.ops.RetryDelivery
	r.f.ops.RetryDelivery = func(ctx context.Context, key string) error {
		if key != "" {
			keyed++
		}
		return retry(ctx, key)
	}
	// Startup, then a ten-minute tick.
	for range 2 {
		if err := r.f.ops.RecoverRevocation(t.Context()); err != nil {
			t.Fatalf("recovery of a lost withdrawal: %v", err)
		}
	}
	if keyed != 0 {
		t.Fatalf("recovery retried the lost withdrawal's delivery %d times", keyed)
	}
	for range 2 {
		code, body := r.revokeOutput0(t)
		if code != http.StatusConflict || !strings.Contains(body, `"code":"ERR_ADVERT_WITHDRAWAL_LOST"`) {
			t.Fatalf("repeat of a lost withdrawal = %d %s", code, body)
		}
	}
	if keyed != 0 || w.creates != 1 {
		t.Fatalf("after the repeats: %d keyed deliveries, %d wallet builds", keyed, w.creates)
	}
	r.assertSent(orderT1, r.mintID())
	r.assertLive("tm_example", "tm_wanted")
	rows := r.p.DoctorUnknownTip()
	if i := slices.IndexFunc(rows, func(row doctor.Result) bool { return row.Code == "advert_withdrawal_lost" }); i < 0 ||
		rows[i].Fields["coin"] != r.outpoint(0) {
		t.Fatalf("doctor rows %+v", rows)
	}
}

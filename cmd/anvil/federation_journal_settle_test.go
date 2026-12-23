package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// S1: the mixed mint is published, tm_example removed and the mint settled.
// The withdrawal's fee input alone is then spent six deep by a competitor.
// The withdrawal changed no store, so output 0 stays listed locally and at
// the tracker, and no tracker ever gets the withdrawal. The wallet keeps
// output 0 unspendable after the retirement and refuses to spend it online,
// so the entry stays journaled: doctor names output 0, reconciliation never
// retries it, and restoring the declaration never mints tm_example again.
func TestLostFeeInputLeavesAdvertPublished(t *testing.T) {
	r := newRemovalOrder(t, mixedNames, true, false, orderT1)
	r.remove("tm_example")
	r.settle(r.mint)
	r.sync()
	w := r.onlyWithdrawal()
	if r.parentJournaled() || !slices.Equal(w.Intent.Outpoints, []string{r.outpoint(0)}) || len(w.Original.Funding) != 2 {
		t.Fatalf("fixture: mint journaled %v, withdrawal %+v", r.parentJournaled(), w.Intent)
	}
	// A delivery pass after the hand-off, while the withdrawal is only signed:
	// it publishes nowhere yet, and the mint alone is live and sent.
	if err := r.a.retryDelivery(t.Context(), r.f.eng, nil, newFederationTestLogger()); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(r.local, w.Original.TxID) {
		t.Fatalf("the signed withdrawal was admitted before it settled: %v", r.local)
	}
	r.assertSent(orderT1, r.mintID())
	r.assertLive("tm_example", "tm_wanted")
	fee := w.Original.Funding[slices.IndexFunc(w.Original.Funding, func(c string) bool { return c != r.outpoint(0) })]
	competitor := r.competeCoin(fee)
	for range 3 {
		r.sync()
	}
	entries := r.entries()
	if len(entries) != 1 || entries[0].Key != w.Key || entries[0].Stage != nodepost.StageSettled || entries[0].Outcome != competitor || len(entries[0].Trackers) != 0 {
		t.Fatalf("journal after the lost withdrawal: %+v", entries)
	}
	r.assertSent(orderT1, r.mintID())
	r.assertLive("tm_example", "tm_wanted")
	if slices.Contains(r.local, w.Original.TxID) || r.revokes.creates != 1 {
		t.Fatalf("the lost withdrawal was admitted (%v) or the outpoint retried (%d builds)", r.local, r.revokes.creates)
	}
	rows := r.p.DoctorUnknownTip()
	i := slices.IndexFunc(rows, func(row doctor.Result) bool { return row.Code == "advert_withdrawal_lost" })
	if i < 0 || rows[i].Fields["coin"] != r.outpoint(0) || rows[i].Fields["txid"] != w.Original.TxID {
		t.Fatalf("doctor rows %+v", rows)
	}
	if row, ok := doctor.SanitizeResult(rows[i]); !ok || row.Status != doctor.StatusWarn || !strings.Contains(row.Summary, r.outpoint(0)) {
		t.Fatalf("doctor row %+v", row)
	}
	if !nodepost.NeedsPostingDoctor(r.f.ops.DataDir) {
		t.Fatal("the CLI doctor skips the lost withdrawal")
	}

	// The wallet: output 0 is not spendable online after the retirement.
	ads, err := r.f.adv.FindAllAdvertisements(overlay.ProtocolSHIP)
	if err != nil {
		t.Fatal(err)
	}
	j := slices.IndexFunc(ads, func(ad *advertiser.Advertisement) bool { return ad.TopicOrService == "tm_example" })
	if j < 0 {
		t.Fatal("output 0 left the local store")
	}
	_, err = r.f.adv.BuildAutomaticRevocation(t.Context(), ads[j:j+1], func([]byte) error {
		t.Fatal("the wallet reserved a spend of output 0")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "not spendable") {
		t.Fatalf("the wallet spent output 0 online: %v", err)
	}

	r.restore("tm_example")
	for range 2 {
		r.sync()
	}
	if r.p.mints != 1 {
		t.Fatalf("%d mints were reserved, want only the original", r.p.mints)
	}
	r.assertLive("tm_example", "tm_wanted")
	r.assertSent(orderT1, r.mintID())
}

package main

import (
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	orderT1 = "https://tracker.invalid"
	orderT2 = "https://second.invalid"
	eight   = 8 * 24 * time.Hour
)

var mixedNames = []string{"tm_example", "tm_wanted"}

func (r *removalOrder) onlyWithdrawal() nodepost.Entry {
	r.t.Helper()
	w := r.withdrawals()
	if len(w) != 1 {
		r.t.Fatalf("journal holds %d withdrawals, want 1", len(w))
	}
	return w[0]
}

func signedTx(t *testing.T, e nodepost.Entry) *transaction.Transaction {
	t.Helper()
	tx, err := transaction.NewTransactionFromBEEF(e.Original.Signed)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

// finish settles a delivered withdrawal and checks nothing remains journaled
// and no second mint was ever reserved.
func (r *removalOrder) finish(withdrawal nodepost.Entry) {
	r.t.Helper()
	if slices.ContainsFunc(r.withdrawals(), func(e nodepost.Entry) bool { return e.Key == withdrawal.Key }) {
		r.settle(signedTx(r.t, withdrawal))
	}
	r.sync()
	if entries := r.entries(); len(entries) != 0 {
		r.t.Fatalf("journal kept %d entries", len(entries))
	}
	if r.p.mints != 1 {
		r.t.Fatalf("%d mints were reserved, want only the original", r.p.mints)
	}
}

// B2, expiry: the parent's only tracker refuses the mint past the expiry. The
// tracker never receives the withdrawal; the local store gets the mint first.
func TestExpiredMintTrackerNeverGetsItsWithdrawal(t *testing.T) {
	r := newRemovalOrder(t, mixedNames, false, true, orderT1)
	r.remove("tm_example")
	r.settle(r.mint)
	r.sync()
	withdrawal := r.onlyWithdrawal()
	if !slices.Equal(withdrawal.Intent.Outpoints, []string{r.outpoint(0)}) {
		t.Fatalf("withdrawal selected %v, want only %s", withdrawal.Intent.Outpoints, r.outpoint(0))
	}
	r.settle(signedTx(t, withdrawal))
	r.clock = eight
	r.sync()
	r.sync()
	r.assertSent(orderT1, r.mintID(), r.mintID())
	r.assertLocalBefore(r.mintID(), withdrawal.Original.TxID)
	r.assertLive("tm_wanted")
	r.finish(withdrawal)
	r.assertSent(orderT1, r.mintID(), r.mintID())
}

// B2, new tracker: a tracker configured after the mint receives neither the
// mint nor its withdrawal; the original tracker receives both, in order.
func TestTrackerAddedAfterMintNeverGetsItsWithdrawal(t *testing.T) {
	r := newRemovalOrder(t, mixedNames, true, false, orderT1)
	r.assertSent(orderT1, r.mintID())
	r.remove("tm_example")
	r.settle(r.mint)
	r.sync(orderT1, orderT2)
	withdrawal := r.onlyWithdrawal()
	// The withdrawal publishes only once it has settled.
	r.sync(orderT1, orderT2)
	r.assertSent(orderT1, r.mintID())
	r.settle(signedTx(t, withdrawal))
	r.sync(orderT1, orderT2)
	r.assertSent(orderT1, r.mintID(), withdrawal.Original.TxID)
	r.assertSent(orderT2)
	r.assertLocalBefore(r.mintID(), withdrawal.Original.TxID)
	r.assertLive("tm_wanted")
	r.trackers = []string{orderT1, orderT2}
	r.finish(withdrawal)
	r.assertSent(orderT2)
}

// B4: a locally admitted mint the tracker still refuses is not deleted when a
// withdrawal of one output is signed. The tracker gets the mint, then the
// withdrawal; a tracker that never recovers never gets the withdrawal.
func TestAdmittedMintFinishesDeliveryBeforeItsWithdrawal(t *testing.T) {
	for _, recovers := range []bool{true, false} {
		t.Run(map[bool]string{true: "tracker recovers", false: "tracker never recovers"}[recovers], func(t *testing.T) {
			r := newRemovalOrder(t, mixedNames, true, true, orderT1)
			r.assertSent(orderT1, r.mintID())
			r.remove("tm_example")
			r.settle(r.mint)
			r.sync()
			withdrawal := r.onlyWithdrawal()
			if !r.parentJournaled() {
				t.Fatal("signing the withdrawal deleted the mint while a tracker still lacked it")
			}
			r.assertSent(orderT1, r.mintID(), r.mintID())
			if recovers {
				r.refuse = func(string, string) bool { return false }
			} else {
				r.clock = eight
			}
			r.sync()
			// The withdrawal publishes only once it has settled.
			r.settle(signedTx(t, withdrawal))
			r.sync()
			if recovers {
				r.assertSent(orderT1, r.mintID(), r.mintID(), r.mintID(), withdrawal.Original.TxID)
			} else {
				r.assertSent(orderT1, r.mintID(), r.mintID(), r.mintID())
			}
			r.assertLocalBefore(r.mintID(), withdrawal.Original.TxID)
			r.assertLive("tm_wanted")
			r.finish(withdrawal)
		})
	}
}

// B3: two withdrawals of one mint, the first or the second settling to a
// competing spend. The mint publishes all three outputs first; each own
// withdrawal then reaches only the mint's delivered tracker, and tm_wanted
// stays advertised by its original output without a second mint.
func TestTwoWithdrawalsOfOneMintWaitForIt(t *testing.T) {
	for _, foreign := range []int{0, 1} {
		t.Run(map[int]string{0: "first withdrawal loses", 1: "second withdrawal loses"}[foreign], func(t *testing.T) {
			r := newRemovalOrder(t, []string{"tm_example", "tm_wanted", "tm_third"}, false, true, orderT1)
			r.trackers = []string{orderT1, orderT2}
			r.remove("tm_example")
			r.settle(r.mint)
			r.sync()
			r.remove("tm_third")
			r.sync()
			children := r.withdrawals()
			if len(children) != 2 || !slices.Equal(children[0].Intent.Outpoints, []string{r.outpoint(0)}) ||
				!slices.Equal(children[1].Intent.Outpoints, []string{r.outpoint(2)}) {
				t.Fatalf("withdrawals %+v, want one for each removed output", children)
			}
			if !r.parentJournaled() {
				t.Fatal("a withdrawal deleted its unfinished mint")
			}
			competitor := r.compete(children[foreign])
			own := children[1-foreign]
			for _, child := range r.withdrawals() {
				if lost := child.Key == children[foreign].Key; lost != (child.Stage == nodepost.StageSettled) ||
					lost && child.Outcome != competitor {
					t.Fatalf("after the competing spend: %s is %s with outcome %q", child.Key, child.Stage, child.Outcome)
				}
			}
			r.sync()
			for _, child := range children {
				if slices.Contains(r.sent[orderT1], child.Original.TxID) {
					t.Fatalf("withdrawal %s reached the tracker before its mint", child.Original.TxID)
				}
			}
			r.refuse = func(string, string) bool { return false }
			for range 3 {
				r.sync()
			}
			// The own withdrawal publishes only once it has settled.
			if slices.Contains(r.sent[orderT1], own.Original.TxID) {
				t.Fatal("the own withdrawal was sent before it settled")
			}
			r.settle(signedTx(t, own))
			r.sync()
			sent := r.sent[orderT1]
			if len(sent) < 2 || sent[len(sent)-2] != r.mintID() || sent[len(sent)-1] != own.Original.TxID ||
				slices.ContainsFunc(sent[:len(sent)-1], func(id string) bool { return id != r.mintID() }) {
				t.Fatalf("tracker received %v, want the mint and then only the own withdrawal %s", sent, own.Original.TxID)
			}
			r.assertSent(orderT2)
			r.assertLocalBefore(r.mintID(), own.Original.TxID)
			if slices.Contains(r.local, children[foreign].Original.TxID) {
				t.Fatal("the losing withdrawal was admitted locally")
			}
			lost := []string{"tm_example", "tm_third"}[foreign]
			r.assertLive("tm_wanted", lost)
			// The losing withdrawal stays journaled: the wallet holds its
			// advert input, so it keeps covering that name.
			entries := r.entries()
			if len(entries) != 1 || entries[0].Key != children[foreign].Key || entries[0].Stage != nodepost.StageSettled ||
				entries[0].Outcome != competitor || r.p.mints != 1 {
				t.Fatalf("journal kept %+v after %d mints, want only the losing withdrawal", entries, r.p.mints)
			}
		})
	}
}

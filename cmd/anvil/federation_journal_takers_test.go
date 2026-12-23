package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
)

var threeNames = []string{"tm_example", "tm_wanted", "tm_third"}

// publishedRecord is a journal record of a finished mint.
type publishedRecord struct {
	TxID      string   `json:"txid"`
	Outpoints []string `json:"outpoints"`
	Trackers  []struct {
		URL    string   `json:"url"`
		Topics []string `json:"topics"`
	} `json:"trackers"`
}

// published reads the journal's records of finished mints.
func (r *removalOrder) published() []publishedRecord {
	r.t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.f.ops.DataDir, publication.JournalFileName))
	if err != nil {
		r.t.Fatal(err)
	}
	var j struct {
		Published []publishedRecord `json:"published"`
	}
	if err := json.Unmarshal(raw, &j); err != nil {
		r.t.Fatal(err)
	}
	return j.Published
}

// lastSent checks the final requests a tracker received, in any order, and
// that every earlier one was the mint.
func (r *removalOrder) lastSent(url string, want ...string) {
	r.t.Helper()
	sent := r.sent[url]
	if len(sent) < len(want) || !slices.Equal(slices.Sorted(slices.Values(sent[len(sent)-len(want):])), slices.Sorted(slices.Values(want))) ||
		slices.ContainsFunc(sent[:len(sent)-len(want)], func(id string) bool { return id != r.mintID() }) {
		r.t.Fatalf("%s received %v, want the mint and then %v", url, sent, want)
	}
}

// S2/S3: after the mint finished and left the journal, a tracker is added
// and tm_third is removed. The withdrawal goes only to the tracker that took
// the mint, and settling it shrinks the mint's record.
func TestWithdrawalAfterFinishedMintReachesOnlyItsTrackers(t *testing.T) {
	r := newRemovalOrder(t, threeNames, true, false, orderT1)
	r.settle(r.mint)
	r.remove()
	r.syncClean()
	if r.parentJournaled() || len(r.published()) != 1 || len(r.published()[0].Outpoints) != 3 {
		t.Fatalf("finished mint: journaled %v, records %+v", r.parentJournaled(), r.published())
	}
	r.trackers = []string{orderT1, orderT2}
	r.remove("tm_third")
	r.syncClean()
	w := r.onlyWithdrawal()
	if w.Intent.Parent != "" || !slices.Equal(w.Intent.Outpoints, []string{r.outpoint(2)}) || !trackersAre(w.Trackers, orderT1) {
		t.Fatalf("withdrawal %+v to %+v, want output 2 to T1 only", w.Intent, w.Trackers)
	}
	r.settle(signedTx(t, w))
	if got := r.published(); len(got) != 1 || !slices.Equal(got[0].Outpoints, []string{r.outpoint(0), r.outpoint(1)}) {
		t.Fatalf("settling the withdrawal left records %+v", got)
	}
	r.syncClean()
	r.assertSent(orderT1, r.mintID(), w.Original.TxID)
	r.assertSent(orderT2)
	r.assertLive("tm_example", "tm_wanted")
	if entries := r.entries(); len(entries) != 0 || r.p.mints != 1 {
		t.Fatalf("journal kept %+v after %d mints", entries, r.p.mints)
	}
}

// Item 4 / the review's repro: the first withdrawal is signed while the mint
// is journaled; then tm_third is removed, T2 added and T1 recovers, while
// this pass's withdrawal build fails. The mint leaves with only one child.
// The second withdrawal, built after, goes only to the mint's tracker.
func TestSecondRemovalAfterParentLeftReachesOnlyMintTrackers(t *testing.T) {
	r := newRemovalOrder(t, threeNames, true, true, orderT1)
	r.remove("tm_example")
	r.settle(r.mint)
	r.sync()
	first := r.onlyWithdrawal()
	r.remove("tm_third")
	r.trackers = []string{orderT1, orderT2}
	r.refuse = func(string, string) bool { return false }
	r.revokes.short = true
	r.sync()
	if r.parentJournaled() || len(r.withdrawals()) != 1 || !trackersAre(r.withdrawals()[0].Trackers, orderT1) {
		t.Fatalf("after the mint left: journaled %v, withdrawals %+v", r.parentJournaled(), r.withdrawals())
	}
	r.revokes.short = false
	r.sync()
	r.sync()
	ws := r.withdrawals()
	if len(ws) != 2 {
		t.Fatalf("withdrawals %+v, want the second one built", ws)
	}
	second := ws[slices.IndexFunc(ws, func(e nodepost.Entry) bool { return e.Key != first.Key })]
	if !slices.Equal(second.Intent.Outpoints, []string{r.outpoint(2)}) || !trackersAre(second.Trackers, orderT1) {
		t.Fatalf("second withdrawal %+v to %+v, want output 2 to T1 only", second.Intent, second.Trackers)
	}
	r.settle(signedTx(t, first))
	r.settle(signedTx(t, second))
	r.sync()
	r.lastSent(orderT1, first.Original.TxID, second.Original.TxID)
	r.assertSent(orderT2)
	r.assertLive("tm_wanted")
	if entries := r.entries(); len(entries) != 0 || r.p.mints != 1 {
		t.Fatalf("journal kept %+v after %d mints", entries, r.p.mints)
	}
}

// Item 4: a journaled mint publishes whether or not its withdrawal can be
// signed. With withdrawal funding short for eight days, the mint's names,
// the wanted ones included, are published locally and at the tracker at
// once; once funding returns the withdrawal follows, to that tracker only.
func TestRemovedMintPublishesWhileItsWithdrawalIsUnfunded(t *testing.T) {
	for name, names := range map[string][]string{"mixed": mixedNames, "all names removed": {"tm_example"}} {
		t.Run(name, func(t *testing.T) {
			r := newRemovalOrder(t, names, false, false, orderT1)
			r.remove("tm_example")
			r.revokes.short = true
			r.settle(r.mint)
			r.sync()
			r.assertSent(orderT1, r.mintID())
			r.assertLive(names...)
			if r.parentJournaled() || len(r.withdrawals()) != 0 || r.revokes.creates == 0 {
				t.Fatalf("after the first pass: journaled %v, withdrawals %d, builds %d", r.parentJournaled(), len(r.withdrawals()), r.revokes.creates)
			}
			r.clock = eight
			r.sync()
			r.assertSent(orderT1, r.mintID())
			r.assertLive(names...)
			r.trackers = []string{orderT1, orderT2}
			r.revokes.short = false
			r.syncClean()
			w := r.onlyWithdrawal()
			if !slices.Equal(w.Intent.Outpoints, []string{r.outpoint(0)}) || !trackersAre(w.Trackers, orderT1) {
				t.Fatalf("withdrawal %+v to %+v, want output 0 to T1 only", w.Intent, w.Trackers)
			}
			r.settle(signedTx(t, w))
			r.syncClean()
			r.assertSent(orderT1, r.mintID(), w.Original.TxID)
			r.assertSent(orderT2)
			r.assertLocalBefore(r.mintID(), w.Original.TxID)
			r.assertLive(names[1:]...)
			if entries := r.entries(); len(entries) != 0 || r.p.mints != 1 {
				t.Fatalf("journal kept %+v after %d mints", entries, r.p.mints)
			}
		})
	}
}

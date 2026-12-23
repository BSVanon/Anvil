package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// legacyWithdrawalOrder builds the v3.10.1 state of the review's repro: the
// mixed mint is published at T1 and has left the journal, and a signed,
// unmined withdrawal of output 0 sits in a version-1 delivery file, not
// submitted locally and still owed to T1. The poster then imports it.
func legacyWithdrawalOrder(t *testing.T) (*removalOrder, *transaction.Transaction) {
	t.Helper()
	r := newRemovalOrder(t, mixedNames, true, false, orderT1)
	r.remove("tm_example")
	r.settle(r.mint)
	r.sync()
	w := r.onlyWithdrawal()
	if r.parentJournaled() || w.Stage != nodepost.StageSigned {
		t.Fatalf("fixture: mint journaled %v, withdrawal %s", r.parentJournaled(), w.Stage)
	}
	dir := r.f.ops.DataDir
	if err := os.Remove(filepath.Join(dir, publication.JournalFileName)); err != nil {
		t.Fatal(err)
	}
	writeLegacyPublicationFixture(t, dir, overlay.TaggedBEEF{Beef: w.Original.Signed}, overlay.ProtocolSHIP,
		[]string{orderT1}, time.Now().Add(-time.Hour))
	if err := r.p.MigrateLegacyDelivery(); err != nil {
		t.Fatal(err)
	}
	entries := r.entries()
	if len(entries) != 1 || entries[0].Kind != nodepost.LegacyDelivery || entries[0].Outcome != w.Original.TxID ||
		entries[0].AdvertMint() || !slices.Equal(entries[0].AdvertNames(), []string{"tm_example"}) ||
		entries[0].LocalAdmitted || !trackersAre(entries[0].Trackers, orderT1) {
		t.Fatalf("imported withdrawal: %+v", entries)
	}
	return r, signedTx(t, w)
}

// assertLegacyHeld checks the imported withdrawal changed no store.
func (r *removalOrder) assertLegacyHeld(id string) {
	r.t.Helper()
	if slices.Contains(r.local, id) {
		r.t.Fatalf("the unmined import was admitted locally: %v", r.local)
	}
	r.assertSent(orderT1, r.mintID())
	r.assertSent(orderT2)
	r.assertLive("tm_example", "tm_wanted")
}

// assertLegacyPublished checks the mined import reached the local store and
// its recorded tracker only, and left the journal.
func (r *removalOrder) assertLegacyPublished(id string) {
	r.t.Helper()
	r.assertSent(orderT1, r.mintID(), id)
	r.assertSent(orderT2)
	r.assertLocalBefore(r.mintID(), id)
	r.assertLive("tm_wanted")
	if entries := r.entries(); len(entries) != 0 {
		r.t.Fatalf("the delivered import stayed journaled: %+v", entries)
	}
}

// Automatic retry: a v3.10.1 withdrawal is neither admitted nor sent before a
// proof of its own txid; after one, it publishes to its recorded tracker.
func TestLegacyWithdrawalWaitsForProofOnAutomaticRetry(t *testing.T) {
	r, tx := legacyWithdrawalOrder(t)
	builds := r.revokes.creates
	for range 2 {
		_ = r.a.retryDelivery(t.Context(), r.f.eng, nil, newFederationTestLogger())
		if err := r.p.Process(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	r.assertLegacyHeld(tx.TxID().String())
	r.settle(tx)
	if err := r.a.retryDelivery(t.Context(), r.f.eng, nil, newFederationTestLogger()); err != nil {
		t.Fatal(err)
	}
	r.assertLegacyPublished(tx.TxID().String())
	if r.revokes.creates != builds || r.p.mints != 1 {
		t.Fatalf("%d withdrawal builds and %d mints after the import", r.revokes.creates-builds, r.p.mints)
	}
}

// Startup admin wiring: the same hold applies to the operator delivery pass,
// which runs at startup and on every tick.
func TestLegacyWithdrawalWaitsForProofAtAdminStartup(t *testing.T) {
	r, tx := legacyWithdrawalOrder(t)
	w := r.manualOrder(t)
	if err := r.f.ops.RetryDelivery(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	r.assertLegacyHeld(tx.TxID().String())
	r.settle(tx)
	if err := r.f.ops.RetryDelivery(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	r.assertLegacyPublished(tx.TxID().String())
	if w.creates != 1 {
		t.Fatalf("%d withdrawal builds, want only the original", w.creates)
	}
}

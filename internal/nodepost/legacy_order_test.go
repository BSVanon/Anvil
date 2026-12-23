package nodepost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// A v3.10.1 withdrawal waits for its journaled v3.10.1 mint. Repro: one
// delivery file holds a locally submitted two-output SHIP mint and a
// withdrawal of its output 0, both owing t1. The withdrawal is proven at
// depth 1 and the mint's first t1 send fails. t1 receives the mint before the
// withdrawal, the withdrawal gets the mint's hand-off, and the mint's record
// lists only output 1 as live. The link is derived after a restart, nothing
// writes the wallet, and the journal stores no link.
func TestLegacyWithdrawalWaitsForItsLegacyMint(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	mint := advertMint(t, 1, overlay.ProtocolSHIP, overlay.ProtocolSHIP)
	child := orderChild(t, mint, 0)
	now := time.Now().UTC()
	raw, err := json.Marshal(map[string]any{"version": 1, "entries": []publication.Entry{
		{TxID: mint.TxID, Protocol: "SHIP", Beef: mint.Signed, FirstSeen: now, LocalSubmitted: true, RemainingTrackers: []string{"https://t1"}},
		{TxID: child.TxID, Protocol: "SHIP", Beef: child.Signed, FirstSeen: now, RemainingTrackers: []string{"https://t1"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, publication.FileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	p := Open(dir, 0, n.deps())
	if err := p.MigrateLegacyDelivery(); err != nil {
		t.Fatal(err)
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 2 || !entries[0].AdvertMint() || !entries[1].Withdrawal() ||
		!AwaitsParent(entries, entries[1]) || Orphaned(entries, entries[1]) {
		t.Fatalf("imports: %+v, %v", entries, err)
	}
	setProof(t, n, child, n.tip, true)
	processFixture(t, p)

	var sent []string
	var local []string
	failMint := 1
	delivery := Delivery{
		Admit: func(_ context.Context, _ Entry, c Candidate) error {
			local = append(local, c.TxID)
			return nil
		},
		Send: func(_ context.Context, _ Entry, c Candidate, tracker Tracker) error {
			if tracker.URL != "https://t1" {
				t.Errorf("sent to %s", tracker.URL)
			}
			if c.TxID == mint.TxID && failMint > 0 {
				failMint--
				return errors.New("tracker unavailable")
			}
			sent = append(sent, c.TxID)
			return nil
		},
	}
	pass := func(wantErr bool) {
		t.Helper()
		if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, delivery); (err != nil) != wantErr {
			t.Fatalf("delivery pass: %v", err)
		}
	}
	pass(true)
	if len(sent) != 0 || len(local) != 0 {
		t.Fatalf("the withdrawal overtook its mint: sent %v, local %v", sent, local)
	}
	// The link is derived from the stored BEEF, so a restart keeps it.
	p = Open(dir, 0, n.deps())
	if entries, err := p.Entries(); err != nil || len(entries) != 2 || !AwaitsParent(entries, entries[1]) {
		t.Fatalf("after restart: %+v, %v", entries, err)
	}
	pass(false)
	entries, err = p.Entries()
	if err != nil || len(entries) != 1 || entries[0].Outcome != child.TxID ||
		!reflect.DeepEqual(entries[0].Trackers, []Tracker{{URL: "https://t1", Topics: []string{"tm_ship"}}}) {
		t.Fatalf("hand-off: %+v, %v", entries, err)
	}
	pass(false)
	if !slices.Equal(sent, []string{mint.TxID, child.TxID}) || !slices.Equal(local, []string{child.TxID}) {
		t.Fatalf("t1 order %v, local %v", sent, local)
	}
	j, err := readJournal(filepath.Join(dir, journalName))
	if err != nil || len(j.Entries) != 0 || len(j.Published) != 1 || j.Published[0].TxID != mint.TxID ||
		!slices.Equal(j.Published[0].Outpoints, []string{outpointOf(mint, 1)}) ||
		!reflect.DeepEqual(j.Published[0].Trackers, []PublishedTracker{{URL: "https://t1", Topics: []string{"tm_ship"}}}) {
		t.Fatalf("final record %+v, %v", j.Published, err)
	}
	if len(n.merged) != 0 || len(n.retired) != 0 {
		t.Fatalf("wallet writes for imports: merged %v, retired %v", n.merged, n.retired)
	}
}

// An import withdrawing adverts of two journaled v3.10.1 mints waits for both
// and goes to the union over its inputs: its imported trackers and each
// mint's hand-off.
func TestLegacyWithdrawalOfTwoLegacyMintsGetsTheUnion(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	mintA := advertMint(t, 1, overlay.ProtocolSHIP)
	mintB := advertMint(t, 2, overlay.ProtocolSHIP, overlay.ProtocolSHIP)
	tx := transaction.NewTransaction()
	for _, in := range []struct {
		mint  Candidate
		index uint32
	}{{mintA, 0}, {mintB, 1}} {
		parent, err := atomicSubject(in.mint.Signed)
		if err != nil {
			t.Fatal(err)
		}
		tx.Inputs = append(tx.Inputs, &transaction.TransactionInput{SourceTXID: parent.TxID(), SourceTxOutIndex: in.index,
			SourceTransaction: parent, UnlockingScript: script.NewFromBytes([]byte{script.OpTRUE})})
	}
	tx.Outputs = []*transaction.TransactionOutput{{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{0x51})}}
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	child := Candidate{TxID: tx.TxID().String(), Signed: beef}
	now := time.Now().UTC()
	raw, err := json.Marshal(map[string]any{"version": 1, "entries": []publication.Entry{
		{TxID: mintA.TxID, Protocol: "SHIP", Beef: mintA.Signed, FirstSeen: now, LocalSubmitted: true, RemainingTrackers: []string{"https://t1"}},
		{TxID: mintB.TxID, Protocol: "SHIP", Beef: mintB.Signed, FirstSeen: now, LocalSubmitted: true, RemainingTrackers: []string{"https://t2"}},
		{TxID: child.TxID, Protocol: "SHIP", Beef: child.Signed, FirstSeen: now, RemainingTrackers: []string{"https://t9"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, publication.FileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	p := Open(dir, 0, n.deps())
	if err := p.MigrateLegacyDelivery(); err != nil {
		t.Fatal(err)
	}
	setProof(t, n, child, n.tip, true)
	processFixture(t, p)
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{"https://t2": true}}
	for range 2 {
		if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err == nil {
			t.Fatal("the failing t2 send was not reported")
		}
	}
	if len(log.local) != 0 || len(log.sent["https://t9"]) != 0 || slices.Contains(log.sent["https://t1"], child.TxID) {
		t.Fatalf("the withdrawal overtook mint B: local %v, sent %v", log.local, log.sent)
	}
	log.fail["https://t2"] = false
	for range 2 {
		if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err != nil {
			t.Fatal(err)
		}
	}
	for url, want := range map[string][]string{
		"https://t1": {mintA.TxID, child.TxID},
		"https://t9": {child.TxID},
	} {
		if !slices.Equal(log.sent[url], want) {
			t.Fatalf("%s received %v, want %v", url, log.sent[url], want)
		}
	}
	if got := log.sent["https://t2"]; len(got) < 2 || got[len(got)-1] != child.TxID || got[len(got)-2] != mintB.TxID {
		t.Fatalf("t2 received %v", got)
	}
	if entries, err := p.Entries(); err != nil || len(entries) != 0 {
		t.Fatalf("entries left: %+v, %v", entries, err)
	}
}

// A single-mint v3.10.1 withdrawal keeps its imported trackers and adds the
// mint's hand-off. v3.10.1 dropped each tracker from a mint's owed list once
// delivered, so t2, which took the mint before the upgrade, is owed the
// withdrawal only through the import's own list. t3 still owed the mint, so
// only the hand-off sends it the withdrawal. Each tracker gets the withdrawal
// only after the mint has finished.
func TestLegacyWithdrawalKeepsImportedTrackersAndGetsHandOff(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	mint := advertMint(t, 1, overlay.ProtocolSHIP, overlay.ProtocolSHIP)
	child := orderChild(t, mint, 0)
	now := time.Now().UTC()
	raw, err := json.Marshal(map[string]any{"version": 1, "entries": []publication.Entry{
		{TxID: mint.TxID, Protocol: "SHIP", Beef: mint.Signed, FirstSeen: now, LocalSubmitted: true, RemainingTrackers: []string{"https://t1", "https://t3"}},
		{TxID: child.TxID, Protocol: "SHIP", Beef: child.Signed, FirstSeen: now, RemainingTrackers: []string{"https://t1", "https://t2"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, publication.FileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	p := Open(dir, 0, n.deps())
	if err := p.MigrateLegacyDelivery(); err != nil {
		t.Fatal(err)
	}
	setProof(t, n, child, n.tip, true)
	processFixture(t, p)
	type send struct{ url, txid string }
	var sent []send
	failMint := 1
	delivery := Delivery{
		Admit: func(context.Context, Entry, Candidate) error { return nil },
		Send: func(_ context.Context, _ Entry, c Candidate, tracker Tracker) error {
			if c.TxID == mint.TxID && failMint > 0 {
				failMint--
				return errors.New("tracker unavailable")
			}
			sent = append(sent, send{tracker.URL, c.TxID})
			return nil
		},
	}
	for range 4 {
		_ = p.RetryDelivery(t.Context(), time.Now(), orderExpiry, delivery)
	}
	got := map[string][]string{}
	lastMint, firstChild := -1, len(sent)
	for i, s := range sent {
		got[s.url] = append(got[s.url], s.txid)
		if s.txid == mint.TxID {
			lastMint = i
		} else if i < firstChild {
			firstChild = i
		}
	}
	for url, want := range map[string][]string{
		"https://t1": {mint.TxID, child.TxID},
		"https://t2": {child.TxID},
		"https://t3": {mint.TxID, child.TxID},
	} {
		if !slices.Equal(got[url], want) {
			t.Fatalf("%s received %v, want %v (all sends %v)", url, got[url], want, sent)
		}
	}
	if lastMint > firstChild {
		t.Fatalf("the withdrawal overtook its mint: %v", sent)
	}
	if entries, err := p.Entries(); err != nil || len(entries) != 0 {
		t.Fatalf("entries left: %+v, %v", entries, err)
	}
}

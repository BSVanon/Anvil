package nodepost

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func reserveManualFixture(p *Poster, key, reference, coin, tracker string) error {
	intent := Intent{
		Names: []string{"tm_fixture"}, Topics: []string{"tm_ship"}, Selection: key,
		Reference: reference, Reserved: []string{coin}, Outpoints: []string{coin},
	}
	return p.Reserve(key, ManualWithdrawal, intent, []Tracker{{URL: tracker, Topics: intent.Topics}}, time.Now())
}

func TestManualJournalReservationCaps(t *testing.T) {
	dir := t.TempDir()
	p := Open(dir, 0, Dependencies{})
	fixture := signedFixture(t, 1, 1)
	txid, _, _ := strings.Cut(fixture.Funding[0], ".")
	const tracker = "https://tracker.invalid"
	if err := reserveManualFixture(p, "too-large", "ref", fixture.Funding[0], tracker+strings.Repeat("a", 9<<20)); !errors.Is(err, ErrNotWritten) {
		t.Fatalf("oversized reservation returned %v", err)
	}
	for i := range EntryCap {
		key := fmt.Sprintf("fixture-%d", i)
		if err := reserveManualFixture(p, key, "ref-"+key, fmt.Sprintf("%s.%d", txid, i), tracker); err != nil {
			t.Fatalf("reserve %s: %v", key, err)
		}
	}
	if err := reserveManualFixture(p, "overflow", "ref-overflow", fmt.Sprintf("%s.%d", txid, EntryCap), tracker); err == nil {
		t.Fatal("journal accepted a reservation over its entry cap")
	}
	reopened := Open(dir, 0, Dependencies{})
	entries, err := reopened.Entries()
	if err != nil || len(entries) != EntryCap || entries[0].Key != "fixture-0" {
		t.Fatalf("cap lost a reservation: %d entries, error %v", len(entries), err)
	}
}

func TestManualJournalUncertainSignedWriteRetainsCandidate(t *testing.T) {
	dir, n, signed := t.TempDir(), newPostTest(), signedFixture(t, 1, 1)
	p := Open(dir, 0, n.deps())
	const key = "withdraw:fixture"
	if err := reserveManualFixture(p, key, signed.Reference, signed.Funding[0], "https://tracker.invalid"); err != nil {
		t.Fatal(err)
	}
	p.sync.file = func(f *os.File) error {
		if f.Name() == dir {
			return fs.ErrPermission
		}
		return f.Sync()
	}
	submit := func() (string, error) {
		return p.Submit(t.Context(), key, signed.Signed, signed.Reference, signed.Funding)
	}
	if id, err := submit(); id != "" || !errors.Is(err, ErrDurability) {
		t.Fatalf("directory sync failure exposed receipt %q: %v", id, err)
	}
	path := filepath.Join(dir, "nodepost-journal.lock")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if id, err := submit(); id != "" || !errors.Is(err, ErrNotWritten) {
		t.Fatalf("retry could not acquire lock but returned %q: %v", id, err)
	}
	reopened := Open(dir, 0, n.deps())
	entries, err := reopened.Entries()
	if err != nil || len(entries) != 1 || entries[0].Stage != StageSigned ||
		entries[0].Original.TxID != signed.TxID || entries[0].LocalAdmitted || len(n.posts) != 0 {
		t.Fatalf("uncertain checkpoint lost the signed candidate or performed delivery: %v", err)
	}
}

func TestJournalBlocksMissingChangeIndex(t *testing.T) {
	dir, network, candidate := t.TempDir(), newPostTest(), signedFixture(t, 1, 1)
	p := Open(dir, 0, network.deps())
	reserveMint(t, p, candidate)
	submitFixture(t, p, candidate)
	path := filepath.Join(dir, journalName)
	current, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(current), `"index":0,`) {
		t.Fatalf("missing baseline index: %v", err)
	}
	damaged := strings.Replace(string(current), `"index":0,`, "", 1)
	if err := os.WriteFile(path, []byte(damaged), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, 0, network.deps()).Entries(); !errors.Is(err, ErrDurability) {
		t.Fatalf("missing index accepted: %v", err)
	}
}

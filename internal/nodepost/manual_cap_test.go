package nodepost

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A re-encoded journal with a valid checksum still keeps the manual limit.
func TestJournalLoadBlocksOversizedManualEntry(t *testing.T) {
	dir := t.TempDir()
	p := Open(dir, 0, Dependencies{})
	fixture := signedFixture(t, 1, 1)
	if err := reserveManualFixture(p, "manual", "ref", fixture.Funding[0], "https://tracker.invalid"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, journalName)
	j, err := readJournal(path)
	if err != nil || len(j.Entries) != 1 {
		t.Fatalf("fixture journal: %v", err)
	}
	j.Entries[0].Trackers[0].URL += strings.Repeat("a", 9<<20)
	data, err := j.encode()
	if err != nil || len(data) <= manualByteCap || len(data) > ByteCap {
		t.Fatalf("fixture size %d outside the manual-to-shared range: %v", len(data), err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, 0, Dependencies{}).Entries(); !errors.Is(err, ErrDurability) {
		t.Fatalf("oversized manual journal loaded: %v", err)
	}
	rows := Open(dir, 0, Dependencies{}).DoctorUnknownTip()
	if len(rows) != 1 || rows[0].Code != "journal_blocked" {
		t.Fatalf("doctor rows = %+v", rows)
	}
}

// The signed checkpoint that cannot fit the manual limit is a definite
// refusal that writes nothing, so the caller can abort the unshared action.
func TestManualSubmitOverLimitIsDefinite(t *testing.T) {
	dir, n, signed := t.TempDir(), newPostTest(), signedFixture(t, 1, 1)
	p := Open(dir, 0, n.deps())
	const key = "withdraw:fixture"
	padded := "https://tracker.invalid/" + strings.Repeat("a", manualByteCap-manualHeadroom-1150)
	if err := reserveManualFixture(p, key, signed.Reference, signed.Funding[0], padded); err != nil {
		t.Fatalf("padded intent does not fit: %v", err)
	}
	for range 2 {
		if id, err := p.Submit(t.Context(), key, signed.Signed, signed.Reference, signed.Funding); id != "" || !errors.Is(err, ErrTooLarge) {
			t.Fatalf("oversized checkpoint = %q, %v", id, err)
		}
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 1 || entries[0].Stage != StageIntent || len(n.posts) != 0 {
		t.Fatalf("definite refusal changed the journal or posted: %v", err)
	}
	if err := p.MarkAbort(key, signed.Reference); err != nil {
		t.Fatal(err)
	}
	if err := p.ConfirmAbort(key, signed.Reference); err != nil || HasPostingState(dir) {
		t.Fatalf("abort did not release the reservation: %v", err)
	}
}

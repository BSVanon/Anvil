package nodepost

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

const heldManualKey = "withdraw:held"

// manualBytes is the size the manual limit measures: the manual entries alone.
func manualBytes(j journal) int {
	manual := journal{Version: j.Version}
	for _, e := range j.Entries {
		if e.Kind == ManualWithdrawal {
			manual.Entries = append(manual.Entries, e)
		}
	}
	data, _ := manual.encode()
	return len(data)
}

func journalBytes(j journal) int {
	data, _ := j.encode()
	return len(data)
}

// padIntent appends an intent of kind holding coin, its tracker URL grown so
// that size(j) is exactly target.
func padIntent(t *testing.T, j *journal, kind Kind, coin string, size func(journal) int, target int) {
	t.Helper()
	intent := &Intent{Names: []string{"tm_pad"}, Topics: []string{"tm_ship"}, Reference: "pad", Reserved: []string{coin}}
	if kind == ManualWithdrawal {
		intent.Selection, intent.Outpoints = "pad", []string{coin}
	}
	const base = "https://pad.invalid/"
	j.Entries = append(j.Entries, Entry{Key: "pad", Kind: kind, Stage: StageIntent, Intent: intent,
		Trackers: []Tracker{{URL: base, Topics: []string{"tm_ship"}}}, FirstSeen: time.Now().UTC()})
	grow := target - size(*j)
	if grow < 0 {
		t.Fatalf("fixture already %d bytes over the target", -grow)
	}
	j.Entries[len(j.Entries)-1].Trackers[0].URL = base + strings.Repeat("a", grow)
	if got := size(*j); got != target {
		t.Fatalf("padded to %d bytes, want %d", got, target)
	}
}

func rowCodes(rows []doctor.Result, key string) []string {
	var codes []string
	for _, row := range rows {
		if row.Fields["topic"] == key {
			codes = append(codes, string(row.Code))
		}
	}
	return codes
}

// A size refusal of a held orphan child shows advert_recovery_too_large
// alongside advert_parent_missing. Repro: a manual child of a settled
// journaled mint and a second manual intent leaving 250 bytes under the
// signing limit are restored without the mint, then the child is replayed.
func TestHeldOrphanSizeRefusalShowsBothReasons(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	p := Open(dir, 0, n.deps())
	mint := orderMint(t, 2)
	ship := []string{"tm_ship"}
	if err := p.Reserve(orderParent, Mint, Intent{Names: []string{"tm_a", "tm_b"}, Topics: ship, Reference: mint.Reference,
		Reserved: mint.Funding}, []Tracker{{URL: "https://t1", Topics: ship}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), orderParent, mint.Signed, mint.Reference, mint.Funding); err != nil {
		t.Fatal(err)
	}
	setProof(t, n, mint, n.tip, true)
	processFixture(t, p)
	child := orderChild(t, mint, 0)
	if err := p.Reserve(heldManualKey, ManualWithdrawal, Intent{Names: []string{"tm_a"}, Topics: ship, Selection: "held",
		Outpoints: child.Funding, Reserved: child.Funding, Parent: orderParent, Reference: child.Reference}, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, journalName)
	j, err := readJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	j.Entries = slices.DeleteFunc(j.Entries, func(e record) bool { return e.Key == orderParent })
	padIntent(t, &j, ManualWithdrawal, signedFixture(t, 9, 9).Funding[0], manualBytes, manualByteCap-manualHeadroom-250)
	if err := saveJournal(path, j); err != nil {
		t.Fatal(err)
	}

	p = Open(dir, 0, n.deps())
	if id, err := p.Submit(t.Context(), heldManualKey, child.Signed, child.Reference, child.Funding); id != "" || !errors.Is(err, ErrTooLarge) {
		t.Fatalf("replay of the oversized orphan = %q, %v", id, err)
	}
	if got := rowCodes(p.Doctor(n.tip), heldManualKey); !slices.Equal(got, []string{"advert_parent_missing", "advert_recovery_too_large"}) {
		t.Fatalf("doctor reasons for the held orphan %v", got)
	}
	if entries, err := p.Entries(); err != nil || entries[0].Stage != StageIntent || len(n.posts) != 0 {
		t.Fatalf("the refused orphan changed: %+v, %v", entries, err)
	}
}

// A shared-journal-limit refusal of a recovered withdrawal shows
// advert_journal_full. Repro: the manual entry is far below its own limit, a
// separate mint intent leaves 250 bytes under the 16 MiB journal limit, and
// the signed manual child is submitted. Removing only the padding lets the
// same submission through and clears the reason.
func TestHeldWithdrawalJournalFullShowsReason(t *testing.T) {
	n, dir, c := newPostTest(), t.TempDir(), signedFixture(t, 1, 1)
	p := Open(dir, 0, n.deps())
	if err := reserveManualFixture(p, heldManualKey, c.Reference, c.Funding[0], "https://tracker.invalid"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, journalName)
	j, err := readJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	padIntent(t, &j, Mint, signedFixture(t, 9, 9).Funding[0], journalBytes, ByteCap-250)
	if err := saveJournal(path, j); err != nil {
		t.Fatal(err)
	}

	p = Open(dir, 0, n.deps())
	if id, err := p.Submit(t.Context(), heldManualKey, c.Signed, c.Reference, c.Funding); id != "" || !errors.Is(err, ErrNotWritten) {
		t.Fatalf("submit into a full journal = %q, %v", id, err)
	}
	rows := p.Doctor(n.tip)
	if got := rowCodes(rows, heldManualKey); !slices.Equal(got, []string{"advert_journal_full"}) || rows[0].Fields["coin"] != c.Funding[0] {
		t.Fatalf("doctor rows for the held withdrawal %+v", rows)
	}
	if row, ok := doctor.SanitizeResult(rows[0]); !ok || !strings.Contains(row.Summary, c.Funding[0]) {
		t.Fatalf("doctor row %+v", row)
	}

	j.Entries = slices.DeleteFunc(j.Entries, func(e record) bool { return e.Key == "pad" })
	if err := saveJournal(path, j); err != nil {
		t.Fatal(err)
	}
	if id, err := p.Submit(t.Context(), heldManualKey, c.Signed, c.Reference, c.Funding); id != c.TxID || err != nil {
		t.Fatalf("submit after the padding left = %q, %v", id, err)
	}
	if got := rowCodes(p.Doctor(n.tip), heldManualKey); len(got) != 0 {
		t.Fatalf("the reason outlived the refusal: %v", got)
	}
}

// The journal-full reason is keyed by the held entry, so an automatic
// withdrawal, which reserves no coin, shows it too. Repro: a recovered signed
// automatic withdrawal is replayed while a mint intent leaves 250 bytes under
// the 16 MiB journal limit. It names each advert output it withdraws, or only
// itself when it records none.
func TestHeldAutomaticWithdrawalJournalFullShowsReason(t *testing.T) {
	const key = "auto-held"
	for name, withOutpoints := range map[string]bool{"outpoints": true, "none": false} {
		t.Run(name, func(t *testing.T) {
			n, dir, c := newPostTest(), t.TempDir(), signedFixture(t, 1, 1)
			p := Open(dir, 0, n.deps())
			intent := Intent{Names: []string{"tm_fixture"}, Topics: []string{"tm_ship"}, Reference: c.Reference}
			if withOutpoints {
				intent.Outpoints = c.Funding
			}
			if err := p.Reserve(key, AutomaticWithdrawal, intent, []Tracker{{URL: "https://tracker.invalid", Topics: intent.Topics}}, time.Now()); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, journalName)
			j, err := readJournal(path)
			if err != nil {
				t.Fatal(err)
			}
			padIntent(t, &j, Mint, signedFixture(t, 9, 9).Funding[0], journalBytes, ByteCap-250)
			if err := saveJournal(path, j); err != nil {
				t.Fatal(err)
			}
			p = Open(dir, 0, n.deps())
			if id, err := p.Submit(t.Context(), key, c.Signed, c.Reference, c.Funding); id != "" || !errors.Is(err, ErrNotWritten) {
				t.Fatalf("replay into a full journal = %q, %v", id, err)
			}
			var rows []doctor.Result
			for _, row := range p.Doctor(n.tip) {
				if row.Fields["topic"] == key {
					rows = append(rows, row)
				}
			}
			if len(rows) != 1 || rows[0].Code != "advert_journal_full" {
				t.Fatalf("doctor rows for the held withdrawal %+v", rows)
			}
			coin, hasCoin := rows[0].Fields["coin"]
			if hasCoin != withOutpoints || withOutpoints && coin != c.Funding[0] {
				t.Fatalf("doctor row fields %+v", rows[0].Fields)
			}
			row, ok := doctor.SanitizeResult(rows[0])
			if !ok || row.Code != "advert_journal_full" || !strings.Contains(row.Summary, key) ||
				strings.Contains(row.Summary, "holding coin") != withOutpoints || strings.Contains(row.Summary, "<nil>") {
				t.Fatalf("doctor row %+v", row)
			}
			if entries, err := p.Entries(); err != nil || entries[0].Stage != StageIntent || len(n.posts) != 0 {
				t.Fatalf("the refused withdrawal changed: %+v, %v", entries, err)
			}
		})
	}
}

// `anvil doctor` asks the daemon for node advert rows only when
// NeedsPostingDoctor holds, so it must hold for a held automatic withdrawal,
// which reserves no coin. Repro: as above, the replay into a full journal is
// refused, the daemon doctor names the entry, and the CLI check sees it. With
// nothing held the check stays false and the CLI makes no daemon call.
func TestCLIDoctorCheckSeesHeldAutomaticWithdrawal(t *testing.T) {
	const key = "auto-held"
	n, dir, c := newPostTest(), t.TempDir(), signedFixture(t, 1, 1)
	if NeedsPostingDoctor(dir) {
		t.Fatal("the CLI check holds with nothing journaled")
	}
	p := Open(dir, 0, n.deps())
	intent := Intent{Names: []string{"tm_fixture"}, Topics: []string{"tm_ship"}, Reference: c.Reference, Outpoints: c.Funding}
	if err := p.Reserve(key, AutomaticWithdrawal, intent, []Tracker{{URL: "https://tracker.invalid", Topics: intent.Topics}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, journalName)
	j, err := readJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	padIntent(t, &j, Mint, signedFixture(t, 9, 9).Funding[0], journalBytes, ByteCap-250)
	if err := saveJournal(path, j); err != nil {
		t.Fatal(err)
	}
	p = Open(dir, 0, n.deps())
	if _, err := p.Submit(t.Context(), key, c.Signed, c.Reference, c.Funding); !errors.Is(err, ErrNotWritten) {
		t.Fatalf("replay into a full journal: %v", err)
	}
	if got := rowCodes(p.Doctor(n.tip), key); len(got) != 1 || got[0] != "advert_journal_full" {
		t.Fatalf("daemon doctor rows %v", got)
	}
	if !NeedsPostingDoctor(dir) {
		t.Fatal("the CLI check misses the held automatic withdrawal, so anvil doctor never shows its reason")
	}
}

package nodepost

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func reserveMint(t *testing.T, p *Poster, c Candidate) {
	t.Helper()
	intent := Intent{Names: []string{"tm_fixture"}, Topics: []string{"tm_ship"}, Reference: c.Reference, Reserved: c.Funding}
	if err := p.Reserve("tm_fixture", Mint, intent, []Tracker{{URL: "https://tracker.example", Topics: intent.Topics}}, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestAdvertJournalV2Stages(t *testing.T) {
	n, dir, c := newPostTest(), t.TempDir(), signedFixture(t, 1, 1)
	p := Open(dir, 0, n.deps())
	reserveMint(t, p, c)
	check := func(stage Stage) Entry {
		t.Helper()
		entries, err := Open(dir, 0, n.deps()).Entries()
		if err != nil || len(entries) != 1 || entries[0].Stage != stage {
			t.Fatalf("journal stage %q: %v (entries %d)", stage, err, len(entries))
		}
		return entries[0]
	}
	entry := check(StageIntent)
	processFixture(t, p)
	if entry.Intent.Reference != c.Reference || entry.Original.TxID != "" || len(n.posts) != 0 {
		t.Fatal("unsigned intent lost its reference or activated posting")
	}
	submitFixture(t, p, c)
	entry = check(StageSigned)
	if entry.Original.TxID != c.TxID || entry.Started != n.tip || entry.Outcome != "" {
		t.Fatal("signed checkpoint does not match the wallet action")
	}
	processFixture(t, p)
	if len(n.posts) != 1 || !bytes.Equal(n.posts[0], c.Signed) {
		t.Fatal("signed action was not posted")
	}
	setProof(t, n, c, n.tip, true)
	processFixture(t, p)
	entry = check(StageSettled)
	if entry.Outcome != c.TxID || entry.LocalAdmitted || !p.Pending(entry.Key) || len(p.Doctor(n.tip+100)) != 0 {
		t.Fatal("settlement lifted coverage or raised the posting alarm before delivery")
	}
}

func TestAdvertJournalV2StrictDecode(t *testing.T) {
	n, dir, c := newPostTest(), t.TempDir(), signedFixture(t, 1, 1)
	p := Open(dir, 0, n.deps())
	reserveMint(t, p, c)
	submitFixture(t, p, c)
	path := filepath.Join(dir, journalName)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	j, err := readJournal(path)
	if err != nil {
		t.Fatal(err)
	}

	replace := func(old, value string) []byte {
		t.Helper()
		result := bytes.Replace(good, []byte(old), []byte(value), 1)
		if bytes.Equal(result, good) {
			t.Fatalf("fixture did not contain %q", old)
		}
		return result
	}
	// Recalculate the checksum for semantic damage. This ensures that those
	// cases exercise semantic validation independently of the checksum.
	badEntry := func(change func(*Entry)) []byte {
		t.Helper()
		damaged := j
		damaged.Entries = append([]record(nil), j.Entries...)
		change(&damaged.Entries[0])
		data, err := damaged.encode()
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for name, bad := range map[string][]byte{
		"duplicate":      replace(`"delivered":false`, `"delivered":false,"delivered":false`),
		"unknown":        replace(`"delivered":false`, `"delivered":false,"other":false`),
		"wrong nesting":  replace(`"delivered":false`, `"tracker":{"delivered":false}`),
		"checksum":       replace(j.Entries[0].Checksum, strings.Repeat("f", 64)),
		"txid":           badEntry(func(e *Entry) { e.Original.TxID = strings.Repeat("f", 64) }),
		"stage":          badEntry(func(e *Entry) { e.Stage = StageIntent }),
		"missing flag":   replace(`,"delivered":false`, ""),
		"null delivered": replace(`"delivered":false`, `"delivered":null`),
		"null abort":     replace(`"abort_pending":false`, `"abort_pending":null`),
		"null admission": replace(`"local_admitted":false`, `"local_admitted":null`),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, bad, 0600); err != nil {
				t.Fatal(err)
			}
			rows := p.Doctor(n.tip)
			if len(rows) != 1 || rows[0].Code != "journal_blocked" ||
				!errors.Is(p.Process(t.Context()), ErrDurability) || len(n.posts) != 0 {
				t.Fatalf("damaged journal was not blocked: %+v", rows)
			}
		})
	}
}

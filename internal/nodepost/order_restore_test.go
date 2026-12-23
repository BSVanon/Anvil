package nodepost

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
)

// restoreOnly rewrites the journal with just the named entries, each
// unchanged with its checksum, as an incomplete restore would.
func restoreOnly(t *testing.T, dir string, keys ...string) {
	t.Helper()
	path := filepath.Join(dir, journalName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var j struct {
		Version int               `json:"version"`
		Entries []json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	kept := j.Entries[:0]
	for _, e := range j.Entries {
		var head struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(e, &head); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(keys, head.Key) {
			kept = append(kept, e)
		}
	}
	j.Entries = kept
	if raw, err = json.Marshal(j); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertParentMissingRows(t *testing.T, p *Poster, tip uint32, keys ...string) {
	t.Helper()
	var got []string
	for _, row := range p.Doctor(tip) {
		if row.Code == "advert_parent_missing" && row.Status == doctor.StatusFail {
			got = append(got, row.Fields["topic"].(string))
		}
	}
	if !slices.Equal(got, keys) {
		t.Fatalf("parent-missing doctor rows for %v, want %v", got, keys)
	}
}

// Restoring only the two signed children, without their parent, never looks
// like a hand-off: even settled, they are neither admitted nor sent.
func TestRestoredChildrenWithoutParentAreHeld(t *testing.T) {
	f, _ := newOrderFixture(t)
	keys := []string{orderParent + "-withdraw-tm_ship", orderParent + "-withdraw-tm_slap"}
	restoreOnly(t, f.dir, keys...)
	p := Open(f.dir, 0, f.n.deps())
	for i, child := range f.children {
		setProof(t, f.n, child, f.n.tip-uint32(i)-1, true)
	}
	processFixture(t, p)
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{}}
	if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err != nil {
		t.Fatal(err)
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 2 || len(log.local) != 0 || len(log.sent) != 0 {
		t.Fatalf("orphaned children were published: local %v, sent %v, entries %d, %v", log.local, log.sent, len(entries), err)
	}
	assertParentMissingRows(t, p, f.n.tip, keys...)
	if !NeedsPostingDoctor(f.dir) {
		t.Fatal("the CLI doctor skips the held children")
	}
}

// Restoring only an intent-stage child: it is never signed, admitted or sent.
func TestRestoredIntentChildWithoutParentIsHeld(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	p := Open(dir, 0, n.deps())
	mint := orderMint(t, 2)
	intent := Intent{Names: []string{"tm_a", "tm_b"}, Topics: []string{"tm_ship"}, Reference: mint.Reference, Reserved: mint.Funding}
	start := time.Now().UTC().Add(-time.Hour)
	if err := p.Reserve(orderParent, Mint, intent, []Tracker{{URL: "https://t1", Topics: intent.Topics}}, start); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), orderParent, mint.Signed, mint.Reference, mint.Funding); err != nil {
		t.Fatal(err)
	}
	setProof(t, n, mint, n.tip, true)
	processFixture(t, p)
	child := orderChild(t, mint, 0)
	const key = orderParent + "-withdraw"
	ci := Intent{Names: []string{"tm_a"}, Topics: []string{"tm_ship"}, Outpoints: child.Funding, Parent: orderParent, Reference: child.Reference}
	if err := p.Reserve(key, AutomaticWithdrawal, ci, []Tracker{{URL: "https://t2", Topics: ci.Topics}}, start); err != nil {
		t.Fatal(err)
	}
	restoreOnly(t, dir, key)
	p = Open(dir, 0, n.deps())
	if _, err := p.Submit(t.Context(), key, child.Signed, child.Reference, child.Funding); !errors.Is(err, ErrPending) {
		t.Fatalf("an orphaned intent was signed: %v", err)
	}
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{}}
	if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err != nil {
		t.Fatal(err)
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 1 || entries[0].Stage != StageIntent || len(log.local) != 0 || len(log.sent) != 0 {
		t.Fatalf("orphaned intent progressed: %+v, local %v, sent %v, %v", entries, log.local, log.sent, err)
	}
	assertParentMissingRows(t, p, n.tip, key)
}

// journalWrites records every journal state written through the sync hook.
func journalWrites(p *Poster) *[]journal {
	var writes []journal
	p.sync.file = func(f *os.File) error {
		if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
			raw, err := os.ReadFile(f.Name())
			var j journal
			if err != nil || decodeStrict(raw, &j) != nil {
				return errors.New("unreadable journal write")
			}
			writes = append(writes, j)
		}
		return f.Sync()
	}
	return &writes
}

// A signed withdrawal waiting to settle is posting work: the posting alarm
// names it and the delivery warning does not count it until it settles.
func TestSignedWithdrawalReadsAsPosting(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	p := Open(dir, 0, n.deps())
	mint := orderMint(t, 1)
	child := orderChild(t, mint, 0)
	intent := Intent{Names: []string{"tm_a"}, Topics: []string{"tm_ship"}, Outpoints: child.Funding, Reference: child.Reference}
	if err := p.Reserve("withdraw", AutomaticWithdrawal, intent, []Tracker{{URL: "https://t1", Topics: intent.Topics}}, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), "withdraw", child.Signed, child.Reference, child.Funding); err != nil {
		t.Fatal(err)
	}
	if count, err := publication.PendingOlderThan(dir, time.Minute, time.Now()); err != nil || count != 0 {
		t.Fatalf("the delivery warning counts %d unsettled withdrawals (%v)", count, err)
	}
	rows := p.Doctor(n.tip + DefaultAlarmBlocks)
	if len(rows) != 1 || rows[0].Code != "advert_pending" || rows[0].Fields["topic"] != "withdraw" {
		t.Fatalf("posting rows %+v", rows)
	}
	setProof(t, n, child, n.tip, true)
	processFixture(t, p)
	if count, err := publication.PendingOlderThan(dir, time.Minute, time.Now()); err != nil || count != 1 {
		t.Fatalf("the delivery warning counts %d settled withdrawals (%v), want 1", count, err)
	}
	if rows := p.Doctor(n.tip + DefaultAlarmBlocks); len(rows) != 0 {
		t.Fatalf("a settled withdrawal raised posting rows %+v", rows)
	}
}

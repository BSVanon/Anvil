package nodepost

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	orderParent = "advert-parent"
	orderExpiry = 7 * 24 * time.Hour
)

// orderMint returns a mint candidate with one output per name.
func orderMint(t *testing.T, outputs int) Candidate {
	t.Helper()
	c := signedFixture(t, 1, 7)
	tx, err := atomicSubject(c.Signed)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < outputs; i++ {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{byte(10 + i)})})
	}
	if c.Signed, err = tx.AtomicBEEF(false); err != nil {
		t.Fatal(err)
	}
	c.TxID, c.Reference = tx.TxID().String(), "mint"
	return c
}

// orderChild spends one output of mint.
func orderChild(t *testing.T, mint Candidate, index uint32) Candidate {
	t.Helper()
	parent, err := atomicSubject(mint.Signed)
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.Inputs = []*transaction.TransactionInput{{SourceTXID: parent.TxID(), SourceTxOutIndex: index,
		SourceTransaction: parent, UnlockingScript: script.NewFromBytes([]byte{script.OpTRUE})}}
	tx.Outputs = []*transaction.TransactionOutput{{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{byte(40 + index)})}}
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	coin := (transaction.Outpoint{Txid: *parent.TxID(), Index: index}).String()
	return Candidate{TxID: tx.TxID().String(), Signed: beef, Reference: "child-" + coin, Funding: []string{coin}}
}

type orderFixture struct {
	n        *postTest
	dir      string
	mint     Candidate
	children []Candidate
	start    time.Time
}

// newOrderFixture settles a three-name mint (tm_a, tm_b, tm_c) for trackers
// t1, t2 and t3, then records withdrawals of tm_a (SHIP) and tm_b (SLAP).
// Each withdrawal reserved t1, t2 and a tracker t4 configured after the mint.
func newOrderFixture(t *testing.T) (*orderFixture, *Poster) {
	t.Helper()
	f := &orderFixture{n: newPostTest(), dir: t.TempDir(), start: time.Now().UTC().Add(-time.Hour)}
	p := Open(f.dir, 0, f.n.deps())
	f.mint = orderMint(t, 3)
	both := []string{"tm_ship", "tm_slap"}
	intent := Intent{Names: []string{"tm_a", "tm_b", "tm_c"}, Topics: both, Reference: f.mint.Reference, Reserved: f.mint.Funding}
	trackers := []Tracker{{URL: "https://t1", Topics: []string{"tm_ship"}}, {URL: "https://t2", Topics: both}, {URL: "https://t3", Topics: both}}
	if err := p.Reserve(orderParent, Mint, intent, trackers, f.start); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), orderParent, f.mint.Signed, f.mint.Reference, f.mint.Funding); err != nil {
		t.Fatal(err)
	}
	setProof(t, f.n, f.mint, f.n.tip, true)
	processFixture(t, p)
	for i, topic := range []string{"tm_ship", "tm_slap"} {
		child := orderChild(t, f.mint, uint32(i))
		key := orderParent + "-withdraw-" + topic
		reserved := []Tracker{{URL: "https://t1", Topics: []string{topic}}, {URL: "https://t2", Topics: []string{topic}}, {URL: "https://t4", Topics: []string{topic}}}
		ci := Intent{Names: []string{[]string{"tm_a", "tm_b"}[i]}, Topics: []string{topic}, Outpoints: child.Funding, Parent: orderParent, Reference: child.Reference}
		if err := p.Reserve(key, AutomaticWithdrawal, ci, reserved, f.start); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Submit(t.Context(), key, child.Signed, child.Reference, child.Funding); err != nil {
			t.Fatal(err)
		}
		f.children = append(f.children, child)
	}
	return f, p
}

type orderLog struct {
	local []string
	sent  map[string][]string
	fail  map[string]bool
}

func (l *orderLog) delivery() Delivery {
	return Delivery{
		Admit: func(_ context.Context, _ Entry, c Candidate) error {
			l.local = append(l.local, c.TxID)
			return nil
		},
		Send: func(_ context.Context, _ Entry, c Candidate, tracker Tracker) error {
			l.sent[tracker.URL] = append(l.sent[tracker.URL], c.TxID)
			if l.fail[tracker.URL] {
				return errors.New("tracker unavailable")
			}
			return nil
		},
	}
}

func TestParentHandOffGivesWithdrawalsOnlyDeliveredTrackers(t *testing.T) {
	f, p := newOrderFixture(t)
	entries, err := p.Entries()
	if err != nil || len(entries) != 3 || !slices.Equal(entries[0].Intent.Names, []string{"tm_c"}) {
		t.Fatalf("recording the withdrawals deleted the parent or kept its withdrawn names: %+v, %v", entries, err)
	}
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{"https://t3": true}}
	// The parent's delivery takes longer than the expiry: t3 is dropped.
	handOff := f.start.Add(orderExpiry + time.Hour)
	if err := p.RetryDelivery(t.Context(), handOff, orderExpiry, log.delivery()); err != nil {
		t.Fatal(err)
	}
	mint := f.mint.TxID
	for url, want := range map[string][]string{"https://t1": {mint}, "https://t2": {mint}, "https://t3": {mint}} {
		if !slices.Equal(log.sent[url], want) {
			t.Fatalf("%s received %v before the hand-off, want only the mint", url, log.sent[url])
		}
	}
	if !slices.Equal(log.local, []string{mint}) {
		t.Fatalf("local store received %v before the hand-off, want only the mint", log.local)
	}

	entries, err = Open(f.dir, 0, f.n.deps()).Entries()
	if err != nil || len(entries) != 2 {
		t.Fatalf("after the parent's removal: %d entries, %v", len(entries), err)
	}
	want := [][]Tracker{
		{{URL: "https://t1", Topics: []string{"tm_ship"}}, {URL: "https://t2", Topics: []string{"tm_ship"}}},
		{{URL: "https://t2", Topics: []string{"tm_slap"}}},
	}
	for i, child := range entries {
		if child.Original.TxID != f.children[i].TxID || !child.FirstSeen.Equal(handOff) || !trackersEqual(child.Trackers, want[i]) {
			t.Fatalf("withdrawal %d after the hand-off: trackers %+v, window from %v, want %+v from %v",
				i, child.Trackers, child.FirstSeen, want[i], handOff)
		}
	}

	// Signed but not settled, the withdrawals publish nowhere yet.
	if err := p.RetryDelivery(t.Context(), handOff.Add(time.Minute), orderExpiry, log.delivery()); err != nil ||
		!slices.Equal(log.local, []string{mint}) || len(log.sent["https://t1"]) != 1 || len(log.sent["https://t2"]) != 1 {
		t.Fatalf("unsettled withdrawals were published: local %v, sent %v, %v", log.local, log.sent, err)
	}
	for i, child := range f.children {
		setProof(t, f.n, child, f.n.tip-uint32(i)-1, true)
	}
	processFixture(t, p)

	// The window starts when delivery can start, so a failure an hour later is kept.
	log.fail["https://t2"] = true
	if err := p.RetryDelivery(t.Context(), handOff.Add(time.Hour), orderExpiry, log.delivery()); err == nil {
		t.Fatal("tracker failure was not reported")
	}
	if entries, err := p.Entries(); err != nil || len(entries) != 2 {
		t.Fatalf("a withdrawal lost its fresh delivery window: %d entries, %v", len(entries), err)
	}
	if err := p.RetryDelivery(t.Context(), handOff.Add(orderExpiry+time.Hour), orderExpiry, log.delivery()); err != nil {
		t.Fatal(err)
	}
	child0, child1 := f.children[0].TxID, f.children[1].TxID
	for url, want := range map[string][]string{
		"https://t1": {mint, child0},
		"https://t2": {mint, child0, child1, child0, child1},
		"https://t3": {mint},
	} {
		if !slices.Equal(log.sent[url], want) {
			t.Fatalf("%s received %v, want %v", url, log.sent[url], want)
		}
	}
	if len(log.sent["https://t4"]) != 0 || !slices.Equal(log.local, []string{mint, child0, child1}) {
		t.Fatalf("tracker configured after the mint received %v; local order %v", log.sent["https://t4"], log.local)
	}
	if entries, err := p.Entries(); err != nil || len(entries) != 0 || len(log.sent["https://t1"]) != 2 {
		t.Fatalf("journal kept %d entries (%v); t1 received %v", len(entries), err, log.sent["https://t1"])
	}
}

func trackersEqual(got, want []Tracker) bool {
	return slices.EqualFunc(got, want, func(a, b Tracker) bool {
		return a.URL == b.URL && slices.Equal(a.Topics, b.Topics) && !a.Delivered
	})
}

func TestParentHandOffIsOneJournalWrite(t *testing.T) {
	f, p := newOrderFixture(t)
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{}}
	// The parent is admitted and delivered everywhere, so the next pass makes
	// exactly one write: the removal with the hand-off. Fail that write.
	if err := p.update(func(j *journal) error {
		j.Entries[0].LocalAdmitted = true
		for i := range j.Entries[0].Trackers {
			j.Entries[0].Trackers[i].Delivered = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := p.Entries()
	if err != nil {
		t.Fatal(err)
	}
	p.sync.file = func(*os.File) error { return os.ErrPermission }
	if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); !errors.Is(err, ErrNotWritten) {
		t.Fatalf("failed removal write = %v", err)
	}
	after, err := Open(f.dir, 0, f.n.deps()).Entries()
	if err != nil || len(after) != 3 || after[0].Key != orderParent {
		t.Fatalf("a failed write lost the parent: %d entries, %v", len(after), err)
	}
	for i := 1; i < 3; i++ {
		if !trackersEqual(after[i].Trackers, before[i].Trackers) || !after[i].FirstSeen.Equal(before[i].FirstSeen) {
			t.Fatalf("a failed write changed withdrawal %d: %+v", i, after[i])
		}
	}
	if len(log.local) != 0 || len(log.sent) != 0 {
		t.Fatalf("a failed write delivered %v locally and %v remotely", log.local, log.sent)
	}
	p.sync = diskSync
	writes := journalWrites(p)
	if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err != nil {
		t.Fatal(err)
	}
	after, err = p.Entries()
	if err != nil || len(after) != 2 || len(after[0].Trackers) != 3 || len(after[1].Trackers) != 2 {
		t.Fatalf("hand-off after the retry: %+v, %v", after, err)
	}
	// Every journal state written is the parent with untouched withdrawals,
	// or no parent and handed-off withdrawals, and the hand-off is one write.
	if len(*writes) != 1 {
		t.Fatalf("the hand-off took %d journal writes, want one", len(*writes))
	}
	for _, w := range *writes {
		parent := slices.ContainsFunc(w.Entries, func(e record) bool { return e.Key == orderParent })
		children := slices.DeleteFunc(slices.Clone(w.Entries), func(e record) bool { return e.Key == orderParent })
		for k, child := range children {
			untouched := child.Intent.Parent == orderParent && trackersEqual(child.Trackers, before[k+1].Trackers)
			handed := child.Intent.Parent == "" && trackersEqual(child.Trackers, after[k].Trackers)
			if parent && !untouched || !parent && !handed {
				t.Fatalf("a journal write has parent %v with withdrawal %s at parent %q, trackers %+v", parent, child.Key, child.Intent.Parent, child.Trackers)
			}
		}
	}
}

// A withdrawal waiting on its parent is delivery work: the posting alarm is
// for chain posting only, and the delivery warning counts the waiting entry.
func TestWaitingWithdrawalReadsAsDelivery(t *testing.T) {
	f, p := newOrderFixture(t)
	for i, child := range f.children {
		setProof(t, f.n, child, f.n.tip-uint32(i)-1, true)
	}
	processFixture(t, p)
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{"https://t3": true}}
	if err := p.RetryDelivery(t.Context(), f.start, orderExpiry, log.delivery()); err == nil {
		t.Fatal("the parent's failing tracker was not reported")
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 3 || entries[1].Stage != StageSettled || entries[2].Stage != StageSettled {
		t.Fatalf("fixture: settled withdrawals waiting on their parent: %+v, %v", entries, err)
	}
	f.n.tip += 2 * DefaultAlarmBlocks
	if rows := p.Doctor(f.n.tip); len(rows) != 0 {
		t.Fatalf("waiting withdrawals raised posting rows: %+v", rows)
	}
	count, err := publication.PendingOlderThan(f.dir, time.Minute, time.Now())
	if err != nil || count != 3 {
		t.Fatalf("delivery warning counts %d entries (%v), want the parent and both waiting withdrawals", count, err)
	}
}

// A withdrawal reserved but not yet signed when its parent finishes is still
// handed off, and its later signing proceeds with the handed-off trackers.
func TestWithdrawalReservedBeforeHandOffStillSubmits(t *testing.T) {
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
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{}}
	now := time.Now().UTC()
	if err := p.RetryDelivery(t.Context(), now, orderExpiry, log.delivery()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), key, child.Signed, child.Reference, child.Funding); err != nil {
		t.Fatalf("signing after the hand-off: %v", err)
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 1 || entries[0].Stage != StageSigned || !entries[0].FirstSeen.Equal(now) ||
		!trackersEqual(entries[0].Trackers, []Tracker{{URL: "https://t1", Topics: []string{"tm_ship"}}}) {
		t.Fatalf("withdrawal after the hand-off: %+v, %v", entries, err)
	}
}

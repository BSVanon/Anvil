package nodepost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// advertMint returns a mint whose outputs are SHIP/SLAP admin tokens, one per
// protocol given, plus a change output. lock varies the txid.
func advertMint(t *testing.T, lock uint32, protocols ...overlay.Protocol) Candidate {
	t.Helper()
	key, _ := ec.PrivateKeyFromBytes(bytes.Repeat([]byte{7}, 32))
	w, err := wallet.NewCompletedProtoWallet(key)
	if err != nil {
		t.Fatal(err)
	}
	c := signedFixture(t, 1, 7)
	tx, err := atomicSubject(c.Signed)
	if err != nil {
		t.Fatal(err)
	}
	tx.LockTime = lock
	var outputs []*transaction.TransactionOutput
	for i, protocol := range protocols {
		s, err := admintoken.NewOverlayAdminToken(w).Lock(t.Context(), protocol, "https://node.example", "tm_"+string(rune('a'+i)))
		if err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, &transaction.TransactionOutput{Satoshis: 1, LockingScript: s})
	}
	tx.Outputs = append(outputs, tx.Outputs...)
	if c.Signed, err = tx.AtomicBEEF(false); err != nil {
		t.Fatal(err)
	}
	c.TxID, c.Reference = tx.TxID().String(), "mint"
	return c
}

func outpointOf(c Candidate, i uint32) string {
	return fmt.Sprintf("%s.%d", c.TxID, i)
}

// finishMint journals, settles and fully delivers a mint, so it leaves the
// journal. t3 keeps failing past the expiry and is dropped.
func finishMint(t *testing.T, n *postTest, p *Poster, mint Candidate) *orderLog {
	t.Helper()
	both := []string{"tm_ship", "tm_slap"}
	intent := Intent{Names: []string{"tm_a", "tm_b", "tm_c"}, Topics: both, Reference: mint.Reference, Reserved: mint.Funding}
	trackers := []Tracker{{URL: "https://t1", Topics: []string{"tm_ship"}}, {URL: "https://t2", Topics: both}, {URL: "https://t3", Topics: both}}
	start := time.Now().UTC().Add(-time.Hour)
	if err := p.Reserve(orderParent, Mint, intent, trackers, start); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), orderParent, mint.Signed, mint.Reference, mint.Funding); err != nil {
		t.Fatal(err)
	}
	setProof(t, n, mint, n.tip, true)
	processFixture(t, p)
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{"https://t3": true}}
	if err := p.RetryDelivery(t.Context(), start.Add(orderExpiry+time.Hour), orderExpiry, log.delivery()); err != nil {
		t.Fatal(err)
	}
	if entries, err := p.Entries(); err != nil || len(entries) != 0 {
		t.Fatalf("finished mint stayed journaled: %+v, %v", entries, err)
	}
	return log
}

func published(t *testing.T, dir string) []PublishedMint {
	t.Helper()
	j, err := readJournal(filepath.Join(dir, journalName))
	if err != nil {
		t.Fatal(err)
	}
	return j.Published
}

func routeOf(t *testing.T, p *Poster, outpoints, topics []string, current []Tracker) []Tracker {
	t.Helper()
	route, err := p.RouteWithdrawal(outpoints, topics, current)
	if err != nil || route.Parent != "" {
		t.Fatalf("route %+v, %v", route, err)
	}
	return route.Trackers
}

var currentSet = []Tracker{{URL: "https://t1", Topics: []string{"tm_ship"}}, {URL: "https://t2", Topics: []string{"tm_ship", "tm_slap"}},
	{URL: "https://t4", Topics: []string{"tm_ship", "tm_slap"}}}

// S2/S3: a withdrawal after the mint finished goes only to the trackers that
// took it; the record survives a restart, shrinks as our withdrawals settle,
// and is dropped when no output is left. A losing withdrawal shrinks nothing.
func TestPublishedRecordRoutesLaterWithdrawals(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	p := Open(dir, 0, n.deps())
	mint := advertMint(t, 1, overlay.ProtocolSHIP, overlay.ProtocolSHIP, overlay.ProtocolSLAP)
	finishMint(t, n, p, mint)
	want := PublishedMint{TxID: mint.TxID, Trackers: []PublishedTracker{{URL: "https://t1", Topics: []string{"tm_ship"}},
		{URL: "https://t2", Topics: []string{"tm_ship", "tm_slap"}}}, Outpoints: []string{outpointOf(mint, 0), outpointOf(mint, 1), outpointOf(mint, 2)}}
	p = Open(dir, 0, n.deps())
	got := published(t, dir)
	if len(got) != 1 || got[0].TxID != want.TxID || !slices.EqualFunc(got[0].Trackers, want.Trackers, func(a, b PublishedTracker) bool {
		return a.URL == b.URL && slices.Equal(a.Topics, b.Topics)
	}) || !slices.Equal(got[0].Outpoints, want.Outpoints) {
		t.Fatalf("record after restart %+v, want %+v", got, want)
	}
	ship := routeOf(t, p, []string{outpointOf(mint, 0)}, []string{"tm_ship"}, currentSet)
	if !trackersEqual(ship, []Tracker{{URL: "https://t1", Topics: []string{"tm_ship"}}, {URL: "https://t2", Topics: []string{"tm_ship"}}}) {
		t.Fatalf("SHIP withdrawal routed to %+v, want t1 and t2 only", ship)
	}
	slap := routeOf(t, p, []string{outpointOf(mint, 2)}, []string{"tm_slap"}, currentSet)
	if !trackersEqual(slap, []Tracker{{URL: "https://t2", Topics: []string{"tm_slap"}}}) {
		t.Fatalf("SLAP withdrawal routed to %+v, want t2 only", slap)
	}

	// A losing withdrawal of output 0 shrinks nothing.
	lost := orderChild(t, mint, 0)
	reserveChild(t, p, "lost", lost, ship)
	n.coin, n.competitor = lost.Funding[0], competitorOf(t, n, lost)
	processFixture(t, p)
	if got := published(t, dir); len(got) != 1 || len(got[0].Outpoints) != 3 {
		t.Fatalf("a losing withdrawal shrank the record: %+v", got)
	}
	n.coin, n.competitor = "", ""
	// Our settled withdrawals shrink the record, then drop it.
	for i, step := range []struct {
		index uint32
		left  []string
	}{{1, []string{outpointOf(mint, 0), outpointOf(mint, 2)}}, {2, []string{outpointOf(mint, 0)}}, {0, nil}} {
		child := orderChild(t, mint, step.index)
		if step.index == 0 {
			// A second attempt at output 0, distinct from the losing one.
			child = relock(t, child, 5)
		}
		reserveChild(t, p, fmt.Sprint("own", i), child, ship)
		setProof(t, n, child, n.tip, true)
		processFixture(t, p)
		got := published(t, dir)
		if step.left == nil && len(got) != 0 || step.left != nil && (len(got) != 1 || !slices.Equal(got[0].Outpoints, step.left)) {
			t.Fatalf("after settling output %d: %+v, want %v", step.index, got, step.left)
		}
	}
	if entries, err := Open(dir, 0, n.deps()).Entries(); err != nil || len(entries) != 4 || !entries[0].Lost() {
		t.Fatalf("journal after the withdrawals: %+v, %v", entries, err)
	}
}

func reserveChild(t *testing.T, p *Poster, key string, child Candidate, trackers []Tracker) {
	t.Helper()
	intent := Intent{Names: []string{"tm_" + key}, Topics: []string{"tm_ship"}, Outpoints: child.Funding, Reference: child.Reference}
	if err := p.Reserve(key, AutomaticWithdrawal, intent, trackers, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), key, child.Signed, child.Reference, child.Funding); err != nil {
		t.Fatal(err)
	}
}

// relock returns the same spend with another lock time and reference.
func relock(t *testing.T, c Candidate, lock uint32) Candidate {
	t.Helper()
	tx, err := atomicSubject(c.Signed)
	if err != nil {
		t.Fatal(err)
	}
	tx.LockTime = lock
	if c.Signed, err = tx.AtomicBEEF(false); err != nil {
		t.Fatal(err)
	}
	c.TxID, c.Reference = tx.TxID().String(), fmt.Sprint(c.Reference, "-", lock)
	return c
}

// competitorOf mines a six-deep competing spend of the child's input.
func competitorOf(t *testing.T, n *postTest, child Candidate) string {
	t.Helper()
	c := relock(t, child, 99)
	setProof(t, n, c, n.tip-5, true)
	return c.TxID
}

// An outpoint with no record, alone or beside a recorded one, falls back to
// the current tracker set.
func TestUnrecordedOutpointUsesCurrentTrackers(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	p := Open(dir, 0, n.deps())
	mint := advertMint(t, 1, overlay.ProtocolSHIP, overlay.ProtocolSHIP, overlay.ProtocolSLAP)
	finishMint(t, n, p, mint)
	other := advertMint(t, 2, overlay.ProtocolSHIP)
	topics := []string{"tm_ship"}
	if got := routeOf(t, p, []string{outpointOf(other, 0)}, topics, currentSet); !trackersEqual(got, []Tracker{
		{URL: "https://t1", Topics: topics}, {URL: "https://t2", Topics: topics}, {URL: "https://t4", Topics: topics}}) {
		t.Fatalf("unrecorded outpoint routed to %+v, want the current set", got)
	}
	if got := routeOf(t, p, []string{outpointOf(mint, 0), outpointOf(other, 0)}, topics, currentSet[2:]); !trackersEqual(got, []Tracker{
		{URL: "https://t1", Topics: topics}, {URL: "https://t2", Topics: topics}, {URL: "https://t4", Topics: topics}}) {
		t.Fatalf("mixed outpoints routed to %+v, want the record's trackers and the current set", got)
	}
}

// The number of records is limited; past it the oldest is dropped and its
// outputs fall back to the current set.
func TestPublishedRecordLimit(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	p := Open(dir, 0, n.deps())
	// The documented limit is 128 records; the constant must not drift.
	const limit = 128
	var mints []Candidate
	for i := range limit + 1 {
		mints = append(mints, advertMint(t, uint32(10+i), overlay.ProtocolSHIP))
	}
	delivered := Entry{Trackers: []Tracker{{URL: "https://t1", Topics: []string{"tm_ship"}, Delivered: true}}}
	if err := p.update(func(j *journal) error {
		for _, m := range mints {
			j.recordPublished(delivered, m)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got := published(t, dir)
	if len(got) != limit || got[0].TxID != mints[1].TxID || got[len(got)-1].TxID != mints[limit].TxID {
		t.Fatalf("%d records kept, first %s", len(got), got[0].TxID)
	}
	topics := []string{"tm_ship"}
	if route := routeOf(t, p, []string{outpointOf(mints[0], 0)}, topics, currentSet[2:]); !trackersEqual(route, []Tracker{{URL: "https://t4", Topics: topics}}) {
		t.Fatalf("dropped record's outpoint routed to %+v, want the current set", route)
	}
	if route := routeOf(t, p, []string{outpointOf(mints[1], 0)}, topics, currentSet[2:]); !trackersEqual(route, []Tracker{{URL: "https://t1", Topics: topics}}) {
		t.Fatalf("kept record's outpoint routed to %+v", route)
	}
}

// A damaged record blocks the journal like a damaged entry.
func TestDamagedPublishedRecordBlocksJournal(t *testing.T) {
	for name, damage := range map[string]func(map[string]any){
		"intact":          nil,
		"changed tracker": func(r map[string]any) { r["trackers"].([]any)[0].(map[string]any)["url"] = "https://t9" },
		"unknown field":   func(r map[string]any) { r["extra"] = true },
		"foreign output":  func(r map[string]any) { r["outpoints"] = []any{"00" + r["txid"].(string)[2:] + ".0"} },
	} {
		t.Run(name, func(t *testing.T) {
			n, dir := newPostTest(), t.TempDir()
			mint := advertMint(t, 1, overlay.ProtocolSHIP, overlay.ProtocolSHIP, overlay.ProtocolSLAP)
			finishMint(t, n, Open(dir, 0, n.deps()), mint)
			path := filepath.Join(dir, journalName)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var j map[string]any
			if err := json.Unmarshal(raw, &j); err != nil {
				t.Fatal(err)
			}
			if damage != nil {
				damage(j["published"].([]any)[0].(map[string]any))
			}
			if raw, err = json.Marshal(j); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			p := Open(dir, 0, n.deps())
			if _, err := p.Entries(); damage == nil {
				if err != nil {
					t.Fatalf("the intact rewrite was refused: %v", err)
				}
				return
			} else if err == nil {
				t.Fatal("a damaged record was accepted")
			}
			if _, err := p.RouteWithdrawal([]string{outpointOf(mint, 0)}, []string{"tm_ship"}, currentSet); err == nil {
				t.Fatal("a damaged record routed a withdrawal")
			}
			if rows := p.Doctor(n.tip); len(rows) != 1 || rows[0].Code != "journal_blocked" {
				t.Fatalf("doctor rows %+v", rows)
			}
		})
	}
}

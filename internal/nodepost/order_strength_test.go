package nodepost

import (
	"slices"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay"
)

// settledAdvertParent journals and settles an advert mint (tm_a and tm_b on
// SHIP, tm_c on SLAP) for t1 and t2, then records a withdrawal of output 0
// linked to it. The mint is not yet delivered.
func settledAdvertParent(t *testing.T) (*postTest, string, *Poster, Candidate, Candidate) {
	t.Helper()
	n, dir := newPostTest(), t.TempDir()
	p := Open(dir, 0, n.deps())
	mint := advertMint(t, 1, overlay.ProtocolSHIP, overlay.ProtocolSHIP, overlay.ProtocolSLAP)
	both, ship := []string{"tm_ship", "tm_slap"}, []string{"tm_ship"}
	intent := Intent{Names: []string{"tm_a", "tm_b", "tm_c"}, Topics: both, Reference: mint.Reference, Reserved: mint.Funding}
	if err := p.Reserve(orderParent, Mint, intent, []Tracker{{URL: "https://t1", Topics: ship}, {URL: "https://t2", Topics: both}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), orderParent, mint.Signed, mint.Reference, mint.Funding); err != nil {
		t.Fatal(err)
	}
	setProof(t, n, mint, n.tip, true)
	processFixture(t, p)
	child := orderChild(t, mint, 0)
	ci := Intent{Names: []string{"tm_a"}, Topics: ship, Outpoints: child.Funding, Parent: orderParent, Reference: child.Reference}
	if err := p.Reserve("child", AutomaticWithdrawal, ci, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), "child", child.Signed, child.Reference, child.Funding); err != nil {
		t.Fatal(err)
	}
	return n, dir, p, mint, child
}

// A withdrawal of ours that settled before its parent finished leaves its
// output out of the parent's record, and no journal state ever has the
// parent removed without that record.
func TestChildSettledBeforeHandOffLeavesTheRecord(t *testing.T) {
	n, dir, p, mint, child := settledAdvertParent(t)
	setProof(t, n, child, n.tip, true)
	processFixture(t, p)
	writes := journalWrites(p)
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{}}
	if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err != nil {
		t.Fatal(err)
	}
	p.sync = diskSync
	got := published(t, dir)
	if len(got) != 1 || got[0].TxID != mint.TxID || !slices.Equal(got[0].Outpoints, []string{outpointOf(mint, 1), outpointOf(mint, 2)}) {
		t.Fatalf("record %+v, want outputs 1 and 2 only", got)
	}
	removed := 0
	for _, w := range *writes {
		if slices.ContainsFunc(w.Entries, func(e record) bool { return e.Key == orderParent }) {
			continue
		}
		removed++
		if !slices.ContainsFunc(w.Published, func(r PublishedMint) bool { return r.TxID == mint.TxID }) {
			t.Fatalf("a journal write removed the parent without its record: %+v", w.Published)
		}
	}
	if removed == 0 {
		t.Fatal("the parent never left the journal")
	}
}

// A withdrawal lost before its parent finished gets no tracker at the
// hand-off, and shrinks nothing.
func TestLostChildGetsNoTrackersAtHandOff(t *testing.T) {
	n, dir, p, mint, child := settledAdvertParent(t)
	n.coin, n.competitor = child.Funding[0], competitorOf(t, n, child)
	processFixture(t, p)
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{}}
	if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err != nil {
		t.Fatal(err)
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 1 || !entries[0].Lost() || entries[0].Intent.Parent != "" || len(entries[0].Trackers) != 0 {
		t.Fatalf("lost child after the hand-off: %+v, %v", entries, err)
	}
	if got := published(t, dir); len(got) != 1 || len(got[0].Outpoints) != 3 {
		t.Fatalf("record %+v, want all three outputs", got)
	}
	if !slices.Equal(log.local, []string{mint.TxID}) || len(log.sent["https://t1"]) != 1 || len(log.sent["https://t2"]) != 1 {
		t.Fatalf("local %v, sent %v", log.local, log.sent)
	}
}

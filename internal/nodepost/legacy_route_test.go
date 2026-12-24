package nodepost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// importLegacyMint imports a locally submitted v3.10.1 mint that still owes
// the remaining trackers. A tracker that took it before the upgrade is in no
// list: v3.10.1 removed it from the owed list once delivered.
func importLegacyMint(t *testing.T, n *postTest, dir string, mint Candidate, remaining ...string) *Poster {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"version": 1, "entries": []publication.Entry{
		{TxID: mint.TxID, Protocol: "SHIP", Beef: mint.Signed, FirstSeen: time.Now().UTC(), LocalSubmitted: true, RemainingTrackers: remaining},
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
	return p
}

// rawPublished reads the journal's published records as plain JSON.
func rawPublished(t *testing.T, dir string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, journalName))
	if err != nil {
		t.Fatal(err)
	}
	var j struct {
		Published []map[string]any `json:"published"`
	}
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	return j.Published
}

var shipOnly = []string{"tm_ship"}

// (A) A finished v3.10.1 mint import's record lists only t1, which took it
// after the upgrade. t5 took it before the upgrade and is in current. A later
// withdrawal of its other output reaches both. A native record carries no
// marker, and removing the import's marker blocks the journal.
func TestImportedMintRecordRoutesToCurrentToo(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	mint := advertMint(t, 1, overlay.ProtocolSHIP, overlay.ProtocolSHIP)
	p := importLegacyMint(t, n, dir, mint, "https://t1")
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{}}
	if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err != nil {
		t.Fatal(err)
	}
	if entries, err := p.Entries(); err != nil || len(entries) != 0 || !slices.Equal(log.sent["https://t1"], []string{mint.TxID}) {
		t.Fatalf("import did not finish: %+v, %v, sent %v", entries, err, log.sent)
	}
	current := []Tracker{{URL: "https://t5", Topics: shipOnly}, {URL: "https://t1", Topics: shipOnly}}
	got := routeOf(t, Open(dir, 0, n.deps()), []string{outpointOf(mint, 1)}, shipOnly, current)
	if !trackersEqual(got, []Tracker{{URL: "https://t1", Topics: shipOnly}, {URL: "https://t5", Topics: shipOnly}}) {
		t.Fatalf("withdrawal of the import's output routed to %+v, want t1 and t5", got)
	}
	records := rawPublished(t, dir)
	if len(records) != 1 || records[0]["txid"] != mint.TxID || records[0]["imported"] != true {
		t.Fatalf("import record %+v", records)
	}

	// A native mint's record carries no marker and routes only to its takers.
	nn, ndir := newPostTest(), t.TempDir()
	np := Open(ndir, 0, nn.deps())
	native := advertMint(t, 2, overlay.ProtocolSHIP, overlay.ProtocolSHIP, overlay.ProtocolSLAP)
	finishMint(t, nn, np, native)
	if records := rawPublished(t, ndir); len(records) != 1 || records[0]["imported"] != nil {
		t.Fatalf("native record %+v", records)
	}
	if got := routeOf(t, np, []string{outpointOf(native, 0)}, shipOnly, current); !trackersEqual(got, []Tracker{
		{URL: "https://t1", Topics: shipOnly}, {URL: "https://t2", Topics: shipOnly}}) {
		t.Fatalf("native record routed to %+v", got)
	}

	// The checksum covers the marker.
	path := filepath.Join(dir, journalName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var j map[string]any
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	delete(j["published"].([]any)[0].(map[string]any), "imported")
	if raw, err = json.Marshal(j); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, 0, n.deps()).Entries(); err == nil {
		t.Fatal("a record with its import marker removed was accepted")
	}
}

// (B) The parent is a journaled v3.10.1 mint import that still owes t1. t5
// took it before the upgrade and is only in current. A native withdrawal of
// its output 0 reaches neither tracker before the mint finishes, then both.
func TestNativeWithdrawalOfImportedMintReachesCurrentAfterParent(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	mint := advertMint(t, 1, overlay.ProtocolSHIP, overlay.ProtocolSHIP)
	p := importLegacyMint(t, n, dir, mint, "https://t1")
	current := []Tracker{{URL: "https://t5", Topics: shipOnly}, {URL: "https://t1", Topics: shipOnly}}
	route, err := p.RouteWithdrawal([]string{outpointOf(mint, 0)}, shipOnly, current)
	if err != nil || route.Parent != "legacy-"+mint.TxID {
		t.Fatalf("route %+v, %v", route, err)
	}
	child := orderChild(t, mint, 0)
	key := "advert-withdraw-tm_a"
	intent := Intent{Names: []string{"tm_a"}, Topics: shipOnly, Outpoints: child.Funding, Parent: route.Parent, Reference: child.Reference}
	if err := p.Reserve(key, AutomaticWithdrawal, intent, route.Trackers, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), key, child.Signed, child.Reference, child.Funding); err != nil {
		t.Fatal(err)
	}
	setProof(t, n, child, n.tip, true)
	processFixture(t, p)

	type send struct{ url, txid string }
	var sent []send
	failMint := 2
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
	for range 2 {
		if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, delivery); err == nil {
			t.Fatal("the failing mint send was not reported")
		}
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 2 || len(sent) != 0 || !AwaitsParent(entries, entries[1]) {
		t.Fatalf("the withdrawal overtook its mint: sent %v, entries %+v, %v", sent, entries, err)
	}
	for range 3 {
		_ = p.RetryDelivery(t.Context(), time.Now(), orderExpiry, delivery)
	}
	got := map[string][]string{}
	for _, s := range sent {
		got[s.url] = append(got[s.url], s.txid)
	}
	for url, want := range map[string][]string{
		"https://t1": {mint.TxID, child.TxID},
		"https://t5": {child.TxID},
	} {
		if !slices.Equal(got[url], want) {
			t.Fatalf("%s received %v, want %v (all sends %v)", url, got[url], want, sent)
		}
	}
	if sent[0] != (send{"https://t1", mint.TxID}) {
		t.Fatalf("the withdrawal overtook its mint: %v", sent)
	}
	if entries, err := p.Entries(); err != nil || len(entries) != 0 {
		t.Fatalf("entries left: %+v, %v", entries, err)
	}
}

// Pin: a native parent's withdrawal gets only the parent's delivered
// trackers. current does not reach the route of a journaled native mint, and
// a tracker the child reserved itself is dropped at the hand-off.
func TestNativeParentHandOffNeverAddsCurrent(t *testing.T) {
	n, dir := newPostTest(), t.TempDir()
	p := Open(dir, 0, n.deps())
	mint := advertMint(t, 1, overlay.ProtocolSHIP, overlay.ProtocolSHIP)
	start := time.Now().UTC()
	mi := Intent{Names: []string{"tm_a", "tm_b"}, Topics: shipOnly, Reference: mint.Reference, Reserved: mint.Funding}
	if err := p.Reserve(orderParent, Mint, mi, []Tracker{{URL: "https://t1", Topics: shipOnly}}, start); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), orderParent, mint.Signed, mint.Reference, mint.Funding); err != nil {
		t.Fatal(err)
	}
	setProof(t, n, mint, n.tip, true)
	processFixture(t, p)
	current := []Tracker{{URL: "https://t5", Topics: shipOnly}, {URL: "https://t1", Topics: shipOnly}}
	route, err := p.RouteWithdrawal([]string{outpointOf(mint, 0)}, shipOnly, current)
	if err != nil || route.Parent != orderParent || len(route.Trackers) != 0 {
		t.Fatalf("native parent's route %+v, %v, want the link and no trackers", route, err)
	}
	child := orderChild(t, mint, 0)
	key := orderParent + "-withdraw"
	ci := Intent{Names: []string{"tm_a"}, Topics: shipOnly, Outpoints: child.Funding, Parent: orderParent, Reference: child.Reference}
	if err := p.Reserve(key, AutomaticWithdrawal, ci, current, start); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Submit(t.Context(), key, child.Signed, child.Reference, child.Funding); err != nil {
		t.Fatal(err)
	}
	setProof(t, n, child, n.tip-1, true)
	processFixture(t, p)
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{}}
	for range 3 {
		if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(log.sent["https://t1"], []string{mint.TxID, child.TxID}) || len(log.sent["https://t5"]) != 0 {
		t.Fatalf("native hand-off sent %v, want only t1", log.sent)
	}
	if entries, err := p.Entries(); err != nil || len(entries) != 0 {
		t.Fatalf("entries left: %+v, %v", entries, err)
	}
}

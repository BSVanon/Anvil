package nodepost

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// importLegacyWithdrawal writes a v3.10.1 delivery file holding one signed,
// unmined withdrawal of output 0 of an advert mint, owed to t1, and imports it.
func importLegacyWithdrawal(t *testing.T) (*postTest, string, *Poster, Candidate, Candidate) {
	t.Helper()
	n, dir := newPostTest(), t.TempDir()
	mint := advertMint(t, 1, overlay.ProtocolSHIP, overlay.ProtocolSHIP)
	child := orderChild(t, mint, 0)
	raw, err := json.Marshal(map[string]any{"version": 1, "entries": []publication.Entry{{
		TxID: child.TxID, Protocol: "SHIP", Beef: child.Signed, FirstSeen: time.Now().UTC().Add(-8 * 24 * time.Hour),
		RemainingTrackers: []string{"https://t1"},
	}}})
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
	if err != nil || len(entries) != 1 || entries[0].Kind != LegacyDelivery || entries[0].AdvertMint() ||
		!slices.Equal(entries[0].AdvertNames(), []string{"tm_a"}) {
		t.Fatalf("imported withdrawal: %+v, %v", entries, err)
	}
	return n, dir, p, mint, child
}

// A v3.10.1 withdrawal is neither admitted nor sent until a proof shows its
// own txid mined; meanwhile its BEEF is re-posted once per block. After the
// proof it publishes to its recorded tracker. No wallet write happens.
func TestLegacyWithdrawalPublishesOnlyOnceMined(t *testing.T) {
	n, dir, p, _, child := importLegacyWithdrawal(t)
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{}}
	deliver := func() {
		t.Helper()
		if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err != nil {
			t.Fatal(err)
		}
	}
	deliver()
	processFixture(t, p)
	processFixture(t, p)
	deliver()
	if len(log.local) != 0 || len(log.sent) != 0 {
		t.Fatalf("unmined import published: local %v, sent %v", log.local, log.sent)
	}
	if len(n.posts) != 1 || !bytes.Equal(n.posts[0], child.Signed) {
		t.Fatalf("unmined import posted %d times this block", len(n.posts))
	}
	n.tip++
	processFixture(t, p)
	if len(n.posts) != 2 {
		t.Fatalf("unmined import not re-posted on the next block: %d posts", len(n.posts))
	}

	setProof(t, n, child, n.tip, true)
	processFixture(t, p)
	entries, err := Open(dir, 0, n.deps()).Entries()
	if err != nil || len(entries) != 1 || !entries[0].SettledAsOurs() ||
		time.Since(entries[0].FirstSeen) > time.Minute {
		t.Fatalf("mined import after restart: %+v, %v", entries, err)
	}
	deliver()
	if !slices.Equal(log.local, []string{child.TxID}) || !slices.Equal(log.sent["https://t1"], []string{child.TxID}) || len(log.sent) != 1 {
		t.Fatalf("mined import: local %v, sent %v", log.local, log.sent)
	}
	if entries, err := p.Entries(); err != nil || len(entries) != 0 {
		t.Fatalf("delivered import stayed journaled: %+v, %v", entries, err)
	}
	if len(n.merged) != 0 || len(n.retired) != 0 {
		t.Fatalf("wallet writes for an import: merged %v, retired %v", n.merged, n.retired)
	}
}

// A v3.10.1 withdrawal whose input a competitor spends six deep is lost: it
// changes no store, sends nothing, stays journaled and doctor names it.
func TestLegacyWithdrawalLostToCompetitorChangesNothing(t *testing.T) {
	n, dir, p, mint, child := importLegacyWithdrawal(t)
	n.coin, n.competitor = child.Funding[0], competitorOf(t, n, child)
	log := &orderLog{sent: map[string][]string{}, fail: map[string]bool{}}
	for range 2 {
		processFixture(t, p)
		if err := p.RetryDelivery(t.Context(), time.Now(), orderExpiry, log.delivery()); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 1 || !entries[0].Lost() || len(entries[0].Trackers) != 0 {
		t.Fatalf("lost import: %+v, %v", entries, err)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, journalName)); err != nil || !strings.Contains(string(raw), `"settled":"`+n.competitor+`"`) {
		t.Fatalf("the loss is not recorded durably: %v", err)
	}
	if len(log.local) != 0 || len(log.sent) != 0 || len(n.merged) != 0 || len(n.retired) != 0 {
		t.Fatalf("lost import changed a store or the wallet: local %v, sent %v, merged %v, retired %v", log.local, log.sent, n.merged, n.retired)
	}
	rows := p.Doctor(n.tip)
	if len(rows) != 1 || rows[0].Code != "advert_withdrawal_lost" || rows[0].Fields["coin"] != outpointOf(mint, 0) ||
		rows[0].Fields["txid"] != child.TxID || !NeedsPostingDoctor(dir) {
		t.Fatalf("doctor rows %+v", rows)
	}
	if row, ok := doctor.SanitizeResult(rows[0]); !ok || !strings.Contains(row.Summary, outpointOf(mint, 0)) {
		t.Fatalf("doctor row %+v", row)
	}
}

// The settlement mark is under the entry checksum: dropping or changing it
// blocks the journal.
func TestLegacySettlementMarkIsChecked(t *testing.T) {
	other := strings.Repeat("ab", 32)
	for name, damage := range map[string]func(string, string) string{
		"intact":  func(s, _ string) string { return s },
		"dropped": func(s, id string) string { return strings.Replace(s, `,"settled":"`+id+`"`, "", 1) },
		"changed": func(s, id string) string { return strings.Replace(s, `"settled":"`+id, `"settled":"`+other, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			n, dir, p, _, child := importLegacyWithdrawal(t)
			setProof(t, n, child, n.tip, true)
			processFixture(t, p)
			path := filepath.Join(dir, journalName)
			raw, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(raw), `,"settled":"`+child.TxID+`"`) {
				t.Fatalf("no settlement mark: %v", err)
			}
			damaged := damage(string(raw), child.TxID)
			if name != "intact" && damaged == string(raw) {
				t.Fatal("damage did not apply")
			}
			if err := os.WriteFile(path, []byte(damaged), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = Open(dir, 0, n.deps()).Entries()
			if name == "intact" && err != nil || name != "intact" && !errors.Is(err, ErrDurability) {
				t.Fatalf("settlement mark %s: %v", name, err)
			}
		})
	}
}

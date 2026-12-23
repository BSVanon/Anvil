package nodepost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/publication"
)

func TestMigrateV3101DeliveryAfterInterruptedRemoval(t *testing.T) {
	dir := t.TempDir()
	c := signedFixture(t, 1, 1)
	firstSeen := time.Now().UTC().Add(-2 * time.Hour)
	old := []publication.Entry{
		{TxID: c.TxID, Protocol: "SHIP", Beef: c.Signed, FirstSeen: firstSeen,
			LocalSubmitted: true, RemainingTrackers: []string{"https://ship.example", "https://both.example"}},
		{TxID: c.TxID, Protocol: "SLAP", Beef: c.Signed, FirstSeen: firstSeen,
			RemainingTrackers: []string{"https://both.example"}},
	}
	fixture, err := json.Marshal(map[string]any{"version": 1, "entries": old})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, publication.FileName)
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	p := Open(dir, 0, Dependencies{})
	if err := p.migrateLegacyDelivery(func(path string) error {
		j, err := readJournal(filepath.Join(dir, journalName))
		if err != nil || len(j.Entries) != 1 {
			t.Fatalf("journal not readable before removal: %v", err)
		}
		return errors.New("interrupted before removing source")
	}); !errors.Is(err, ErrDurability) {
		t.Fatalf("interruption: %v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, fixture) {
		t.Fatalf("source changed before removal: %v", err)
	}
	p = Open(dir, 0, Dependencies{})
	if err := p.MigrateLegacyDelivery(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy source still present: %v", err)
	}
	entries, err := p.Entries()
	if err != nil || len(entries) != 1 {
		t.Fatalf("migration duplicated records: %v", err)
	}
	e := entries[0]
	if e.Kind != LegacyDelivery || e.Stage != StageSettled || e.Outcome != c.TxID ||
		!e.FirstSeen.Equal(firstSeen) || e.LocalAdmitted || !bytes.Equal(e.Legacy.Beef, c.Signed) ||
		!slices.Equal(e.Legacy.LocalTopics, []string{"tm_ship"}) || len(e.Trackers) != 2 ||
		!slices.Equal(e.Trackers[1].Topics, []string{"tm_ship", "tm_slap"}) {
		t.Fatal("migration lost delivery facts")
	}
	if count, err := publication.PendingOlderThan(dir, time.Hour, time.Now()); count != 1 || err != nil {
		t.Fatalf("delivery warning count = %d, %v", count, err)
	}
	if err := p.Process(t.Context()); err != nil || len(p.DoctorUnknownTip()) != 1 || p.DoctorUnknownTip()[0].Code != "legacy_advert_names_unavailable" {
		t.Fatal("legacy fixture without an advert script was not held for repair")
	}
}

func TestMigrateLegacyDeliveryRejectsDuplicateFields(t *testing.T) {
	for _, raw := range []string{
		`{"version":1,"entries":[{}],"entries":[]}`,
		`{"version":1,"entries":[{"protocol":"SHIP","protocol":"SLAP"}]}`,
		`{"version":1,"version":1,"entries":[]}`,
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, publication.FileName)
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		p := Open(dir, 0, Dependencies{})
		if err := p.MigrateLegacyDelivery(); !errors.Is(err, ErrDurability) {
			t.Errorf("duplicate fields accepted: %v", err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != raw {
			t.Errorf("legacy source was changed or removed: %v", err)
		}
	}
}

func TestImportedUnreadableAdvertNamesWarnAndHold(t *testing.T) {
	dir := t.TempDir()
	c := signedFixture(t, 1, 1)
	raw, err := json.Marshal(map[string]any{"version": 1, "entries": []publication.Entry{
		{TxID: c.TxID, Protocol: "SHIP", Beef: c.Signed, FirstSeen: time.Now()},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, publication.FileName), raw, 0600); err != nil {
		t.Fatal(err)
	}
	p := Open(dir, 0, Dependencies{})
	if err := p.MigrateLegacyDelivery(); err != nil {
		t.Fatal(err)
	}
	if err := p.RetryDelivery(t.Context(), time.Now(), publication.Expiry, Delivery{
		Admit: func(context.Context, Entry, Candidate) error {
			t.Error("import with unreadable names attempted local admission")
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	rows := p.DoctorUnknownTip()
	if len(rows) != 1 || rows[0].Code != "legacy_advert_names_unavailable" || rows[0].Status != "warn" ||
		!NeedsPostingDoctor(dir) || !HasPostingState(dir) {
		t.Fatalf("missing held import warning: %+v", rows)
	}
}

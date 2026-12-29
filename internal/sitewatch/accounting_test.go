package sitewatch

import (
	"errors"
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
)

func TestWatchUncertainCapacityUntilRestart(t *testing.T) {
	f := setup(t, true)
	delete(f.cfg.Sites, siteA)
	const rowID = "watch.probe"
	var names []string
	for i := 0; i < maxSites; i++ {
		name := fmt.Sprintf("site-%d.example", i)
		names = append(names, name)
		site := SiteConfig{Origin: point(100 + i)}
		// Fill the cap with probe receipts and leave the version key unused.
		for j := 0; j < maxReceipts/maxSites; j++ {
			site.Subjects = append(site.Subjects, Subject{ID: rowID, Key: doctor.AlertKey("probe", fmt.Sprintf("%d/%d", i, j))})
		}
		f.cfg.Sites[name] = site
		f.latest(name, i+1)
	}
	s := f.open()
	f.pass(s, names...)
	for _, name := range names {
		for _, sub := range f.cfg.Sites[name].Subjects {
			if err := s.MarkDelivered(sub.ID, sub.Key, doctor.StatusWarn, 1); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.MarkDelivered(VersionID, doctor.AlertKey("site", names[0]), doctor.StatusWarn, 1); !errors.Is(err, ErrCapacity) {
		t.Fatalf("receipt over capacity = %v", err)
	}
	f.cfg.Sites[siteA] = SiteConfig{Origin: point(500)}
	if _, err := Open(f.dir, f.cfg); !errors.Is(err, ErrCapacity) {
		t.Fatalf("site configuration over capacity = %v", err)
	}
	delete(f.cfg.Sites, names[0])
	f.latest(siteA, 2)
	s = f.open()
	f.writer.step = fsutil.WriteDirSync
	if err := s.Retry(); !errors.Is(err, ErrWatchState) {
		t.Fatalf("uncertain prune = %v", err)
	}
	f.writer.step = ""
	if err := s.Retry(); err != nil {
		t.Fatal(err)
	}
	if err := f.observe(s, siteA); !errors.Is(err, ErrCapacity) {
		t.Fatalf("site added with reserved charge: %v", err)
	}
	key := doctor.AlertKey("site", names[1])
	if err := s.MarkDelivered(VersionID, key, doctor.StatusWarn, 1); !errors.Is(err, ErrCapacity) {
		t.Fatalf("receipt added with reserved charge: %v", err)
	}
	s = f.open()
	f.pass(s, siteA)
	if err := s.MarkDelivered(VersionID, key, doctor.StatusWarn, 1); err != nil {
		t.Fatal(err)
	}
	if got := s.DeliveryReceipts(VersionID); len(got) != 1 || got[0].Key != key {
		t.Fatal("receipt listing did not filter by ID")
	}
	if got := s.DeliveryReceipts(rowID); len(got) != 150 {
		t.Fatalf("retained receipts = %d, want 150", len(got))
	}
}

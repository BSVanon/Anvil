package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/sitewatch"
)

func TestWatchAcceptanceSubjectCapacity(t *testing.T) {
	rt := &nodeRuntime{cfg: &config.Config{}, logger: quietLogger}
	rt.cfg.Node.DataDir = t.TempDir()
	expected := make(map[string][]sitewatch.Subject)
	for i := 0; i < 16; i++ {
		site := config.WatchSiteConfig{Name: fmt.Sprintf("site-%d.example", i), Origin: fmt.Sprintf("%064x_0", i+1)}
		key := doctor.AlertKey("site", site.Name)
		subjects := []sitewatch.Subject{{ID: doctor.WatchSiteVersionID, Key: key}, {ID: doctor.WatchSiteConfigID, Key: key}}
		for j := 0; j < 8; j++ {
			addr := fmt.Sprintf("192.0.2.%d", 1+i*8+j)
			site.Addrs = append(site.Addrs, addr)
			subjects = append(subjects, sitewatch.Subject{ID: doctor.WatchSiteBytesID,
				Key: doctor.AlertKey("site_gateway", site.Name+"\x00"+addr)})
		}
		expected[site.Name] = subjects
		rt.cfg.Ops.WatchSites = append(rt.cfg.Ops.WatchSites, site)
	}
	open := func() *sitewatch.Store {
		t.Helper()
		rt.watch.store = nil
		rt.buildWatch()
		if rt.watch.store == nil {
			t.Fatal("watch store did not open")
		}
		return rt.watch.store
	}
	s := open()
	for i, site := range rt.cfg.Ops.WatchSites {
		if err := s.Observe(site.Name, sitewatch.Latest{Outpoint: site.Origin}); err != nil {
			t.Fatal(err)
		}
		for _, sub := range expected[site.Name] {
			if err := s.MarkDelivered(sub.ID, sub.Key, doctor.StatusWarn, uint64(i+1)); err != nil {
				t.Fatalf("mark %s for %s: %v", sub.ID, site.Name, err)
			}
		}
	}
	first := &rt.cfg.Ops.WatchSites[0]
	check := func(s *sitewatch.Store, pruned bool) {
		t.Helper()
		for i, site := range rt.cfg.Ops.WatchSites {
			for _, sub := range expected[site.Name] {
				status, epoch, ok := s.Delivered(sub.ID, sub.Key)
				want := !pruned || i != 0
				if ok != want || (ok && (status != doctor.StatusWarn || epoch != uint64(i+1))) {
					t.Fatalf("reopened %s for %s = %s/%d/%t, want receipt present %t", sub.ID, site.Name, status, epoch, ok, want)
				}
			}
		}
		for id, want := range map[string]int{doctor.WatchSiteVersionID: 16, doctor.WatchSiteConfigID: 16, doctor.WatchSiteBytesID: 128} {
			if pruned {
				want -= 1
				if id == doctor.WatchSiteBytesID {
					want -= 7
				}
			}
			if count := len(s.DeliveryReceipts(id)); count != want {
				t.Fatalf("reopened %s count = %d, want %d", id, count, want)
			}
		}
	}
	check(open(), false)

	// Register a ninth address directly at the store boundary to exercise
	// receipt capacity independently of the operator config's address limit.
	first.Addrs = append(first.Addrs, "192.0.2.250")
	s = open()
	extra := doctor.AlertKey("site_gateway", first.Name+"\x00192.0.2.250")
	if err := s.MarkDelivered(doctor.WatchSiteBytesID, extra, doctor.StatusFail, 1); !errors.Is(err, sitewatch.ErrCapacity) {
		t.Fatalf("receipt 161 = %v, want ErrCapacity", err)
	}
	check(open(), false)
	first.Addrs = first.Addrs[:8]
	first.Origin = fmt.Sprintf("%064x_0", 99)
	s = open()
	check(s, true)
	if err := s.Retry(); err != nil {
		t.Fatalf("persist origin prune: %v", err)
	}
	check(open(), true)
}

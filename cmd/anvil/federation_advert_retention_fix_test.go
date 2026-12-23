package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestRetentionHealthyDeselection(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	f.mint()
	f.selected = []string{"tm_ship"}
	f.boot(0)
	f.sync()
	f.assertPair(f.adv, false)
	f.assertAdvert(overlay.ProtocolSHIP, "tm_ship", true)
}

func TestRetentionRemovalOverridesPause(t *testing.T) {
	for _, mode := range []string{"first-upgrade", "damaged", "active"} {
		t.Run(mode, func(t *testing.T) {
			f := newRetentionFixture(t, mode == "damaged")
			f.boot(0)
			f.mint()
			switch mode {
			case "first-upgrade":
				f.removeFile(f.recordPath())
				f.write(f.file, []byte("{"))
				f.boot(0)
			case "damaged":
				f.write(f.recordPath(), []byte("{"))
				f.write(f.file, []byte("{"))
				f.boot(0)
			}
			if mode != "active" && f.bootErr == nil {
				t.Fatal("fixture did not pause withdrawals")
			}
			f.sync()
			f.assertPair(f.adv, true)
			if f.chosen {
				f.admin(http.MethodDelete, "/admin/topics/tm_neutral")
			} else {
				node := newAcceptanceNode(t, "retention-remove")
				node.rewriteConfig(t, func(raw string) string {
					return replaceConfigValue(t, raw, "node", "data_dir", `"`+f.root+`"`)
				})
				runTopicCLIAsRoot(t, "remove", "-config", node.configPath, "tm_neutral")
			}
			f.sync()
			f.assertPair(f.adv, false)
			want := 1
			if f.chosen {
				want = 2 // one withdrawal per protocol
			}
			if f.wallet.revokes != want {
				t.Fatalf("withdrawal builds = %d, want %d", f.wallet.revokes, want)
			}
			mints := f.wallet.mints
			f.write(filepath.Join(f.dir, "tm_other.json"), []byte("{"))
			f.boot(0)
			f.sync()
			f.assertPair(f.adv, false)
			if f.wallet.revokes != want || f.wallet.mints != mints {
				t.Fatalf("restarted removal caused work: %d revokes, %d mints", f.wallet.revokes-want, f.wallet.mints-mints)
			}
		})
	}
}

func TestRetentionCompletesImportedWithdrawalAfterRepair(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	f.mint()
	f.queueSHIPWithdrawal()
	f.write(f.file, []byte("{"))
	f.trackerStatus = http.StatusServiceUnavailable
	f.boot(0)
	f.sync(true)
	f.assertAdvert(overlay.ProtocolSHIP, "tm_neutral", false)
	f.assertAdvert(overlay.ProtocolSLAP, "ls_neutral", true)
	entries := automaticTestEntries(t, automaticAdvertActions(f.adv))
	if len(entries) != 1 || entries[0].Kind != nodepost.LegacyDelivery || !entries[0].LocalAdmitted || f.deliveries != 1 {
		t.Fatalf("imported withdrawal progress: %d entries, %d deliveries", len(entries), f.deliveries)
	}
	f.trackerStatus = http.StatusOK
	f.write(f.file, []byte(acceptanceDeclaration("51")))
	f.selected = []string{"ls_neutral"}
	f.boot(0)
	f.sync()
	if len(automaticTestEntries(t, automaticAdvertActions(f.adv))) != 0 || f.wallet.revokes != 1 || f.deliveries != 2 {
		t.Fatalf("repair did not finish the original withdrawal: %d builds, %d deliveries", f.wallet.revokes, f.deliveries)
	}
	assertNoLegacyAdvertFiles(t, f.root)
}

func TestRetentionTrackerFailureDoesNotStarveBuiltins(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	f.mint(&advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_slap"})
	f.queueSHIPWithdrawal()
	f.removeFile(f.recordPath())
	f.write(f.file, []byte("{"))
	f.selected = []string{"tm_ship"}
	f.trackerStatus = http.StatusServiceUnavailable
	f.boot(0)
	f.sync(true)
	// The settled withdrawal publishes on the next pass; the tracker refuses.
	_ = automaticAdvertActions(f.adv).retryDelivery(t.Context(), f.eng, nil, newFederationTestLogger())
	f.assertAdvert(overlay.ProtocolSLAP, "ls_neutral", true)
	f.assertAdvert(overlay.ProtocolSHIP, "tm_ship", true)
	f.assertAdvert(overlay.ProtocolSHIP, "tm_slap", false)
	entries := automaticTestEntries(t, automaticAdvertActions(f.adv))
	if len(entries) != 3 || entries[0].Kind != nodepost.LegacyDelivery || !entries[0].LocalAdmitted {
		t.Fatal("pending tracker delivery did not survive alongside the other transactions")
	}
}

func TestRetentionRecoversLostDeclarations(t *testing.T) {
	for _, path := range []string{"legacy", "chosen"} {
		t.Run(path, func(t *testing.T) {
			f := newRetentionFixture(t, path == "chosen")
			f.boot(0)
			f.mint()
			f.removeFile(f.file)
			f.removeFile(f.recordPath())
			f.boot(0)
			f.sync()
			f.assertPair(f.adv, true)
			record, err := operations.ReadAdvertRetention(f.dir)
			if len(record) != 2 || err != nil || f.wallet.revokes != 0 {
				t.Fatalf("lost declaration: record=%+v err=%v withdrawal builds=%d", record, err, f.wallet.revokes)
			}
		})
	}
}

func TestRetentionRechecksImmediatelyBeforeBuild(t *testing.T) {
	for _, path := range []string{"legacy", "chosen"} {
		t.Run(path, func(t *testing.T) {
			f := newRetentionFixture(t, path == "chosen")
			f.boot(0)
			f.mint(&advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_unused"})
			f.builtins = []string{"tm_kvstore"}
			f.selected = []string{"tm_neutral", "ls_neutral", "tm_kvstore"}
			f.boot(0)
			called := false
			f.beforeMint = func() {
				called = true
				f.write(f.recordPath(), []byte("{"))
			}
			f.sync(true)
			f.assertAdvert(overlay.ProtocolSHIP, "tm_unused", true)
			if !called || f.wallet.revokes != 0 {
				t.Fatalf("intervening damage=%v withdrawal builds=%d", called, f.wallet.revokes)
			}
		})
	}
}

func (f *retentionFixture) assertAdvert(protocol overlay.Protocol, name string, present bool) {
	f.t.Helper()
	ads, err := f.adv.FindAllAdvertisements(protocol)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, ad := range ads {
		if ad.TopicOrService == name {
			if !present {
				f.t.Errorf("unexpected %s %s advert", protocol, name)
			}
			return
		}
	}
	if present {
		f.t.Errorf("missing %s %s advert", protocol, name)
	}
}

func (f *retentionFixture) queueSHIPWithdrawal() {
	f.t.Helper()
	ads, err := f.adv.FindAllAdvertisements(overlay.ProtocolSHIP)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, ad := range ads {
		if ad.TopicOrService != "tm_neutral" {
			continue
		}
		tagged, err := f.adv.RevokeAdvertisements([]*advertiser.Advertisement{ad})
		if err != nil {
			f.t.Fatal(err)
		}
		// A v3.10.1 withdrawal publishes only once mined: the fixture chain
		// holds its proof, so the poster's next pass settles it.
		tx, err := transaction.NewTransactionFromBEEF(tagged.Beef)
		if err != nil {
			f.t.Fatal(err)
		}
		f.wallet.keepProofFixture(tx)
		writeLegacyPublicationFixture(f.t, f.root, tagged, overlay.ProtocolSHIP, []string{"https://tracker.example"}, time.Now())
		return
	}
	f.t.Fatal("no declared SHIP advert to queue")
}

func (f *retentionFixture) recordPath() string {
	return filepath.Join(f.root, operations.AdvertRetentionFile)
}

func (f *retentionFixture) removeFile(path string) {
	f.t.Helper()
	if err := os.Remove(path); err != nil {
		f.t.Fatal(err)
	}
}

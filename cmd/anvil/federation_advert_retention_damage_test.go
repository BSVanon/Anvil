package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

func TestDeclaredAdvertRecordDamagePausesAllWithdrawal(t *testing.T) {
	for _, event := range []string{"corrupt", "symlink", "oversized"} {
		t.Run(event, func(t *testing.T) {
			f := newRetentionFixture(t, event != "corrupt")
			f.boot(0)
			f.mint(&advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_untracked"})
			f.write(f.file, []byte("{"))
			record := filepath.Join(f.root, "declared-adverts.json")
			valid, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			switch event {
			case "corrupt":
				f.write(record, []byte(`{"version":1,"names":[]}`))
			case "symlink":
				if err := os.Remove(record); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(f.root, "valid-advert-record.json")
				f.write(target, valid)
				if err := os.Symlink(target, record); err != nil {
					t.Fatal(err)
				}
			case "oversized":
				f.write(record, append(valid, bytes.Repeat([]byte(" "), operations.MaxAdvertRetentionBytes-len(valid)+1)...))
			}
			f.boot(0)
			f.sync()
			if f.wallet.revokes != 0 {
				t.Errorf("unsafe record caused %d revocation builds", f.wallet.revokes)
			}
			f.assertPair(f.adv, true)
			f.assertDoctor("", "advert_retention_unavailable")
		})
	}
}

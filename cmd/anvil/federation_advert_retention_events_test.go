package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestDeclaredAdvertisementsSurviveQuotaAndRekey(t *testing.T) {
	for _, path := range []string{"legacy", "chosen"} {
		t.Run(path, func(t *testing.T) {
			f := newRetentionFixture(t, path == "chosen")
			f.boot(0)
			f.mint()

			submit := func(body []byte) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/octet-stream")
				req.Header.Set("X-Topics", `["tm_neutral"]`)
				res := httptest.NewRecorder()
				v3engine.NewHandlers(f.eng).Submit(res, req)
				return res
			}
			matching := script.Script{script.OpTRUE}
			padding := script.Script(append([]byte{0x00, 0x6a, 0x4d, 0xb8, 0x0b}, make([]byte, 3000)...))
			large := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &matching},
				&transaction.TransactionOutput{LockingScript: &padding})
			largeBEEF, err := large.AtomicBEEF(true)
			if err != nil {
				t.Fatal(err)
			}
			if res := submit(largeBEEF); res.Code != http.StatusOK {
				t.Fatalf("initial submit: %d %s", res.Code, res.Body)
			}
			size, counted, err := f.store.TopicStoredSize("tm_neutral")
			if err != nil || !counted || size.Bytes == 0 {
				t.Fatalf("declared topic size: %+v %v %v", size, counted, err)
			}
			f.boot(int64(size.Bytes))
			smallBEEF, _ := declaredKnobBEEF(t, 1)
			if res := submit(smallBEEF); res.Code != http.StatusInsufficientStorage {
				t.Fatalf("quota submit: %d %s", res.Code, res.Body)
			}
			f.sync()
			if f.wallet.revokes != 0 || f.deliveries != 0 {
				t.Fatalf("quota triggered withdrawal: %d builds, %d deliveries", f.wallet.revokes, f.deliveries)
			}
			f.assertPair(f.adv, true)

			oldWallet := f.wallet
			f.rekey()
			f.boot(int64(size.Bytes))
			f.sync()
			f.assertPair(f.adv, true)
			f.assertPair(federation.NewAdvertiser(oldWallet, retentionDomain, f.ship, f.slap, f.store), true)
			if f.wallet.revokes != 0 || oldWallet.revokes != 0 {
				t.Fatal("identity change attempted an advertisement withdrawal")
			}

			// Also combine a re-key with a boot refusal. The old identity
			// keeps its adverts and the new identity cannot advertise a
			// declaration that it did not load.
			f.write(f.file, []byte("{"))
			f.rekey()
			f.boot(int64(size.Bytes))
			f.sync()
			f.assertPair(f.adv, false)
			f.assertPair(federation.NewAdvertiser(oldWallet, retentionDomain, f.ship, f.slap, f.store), true)
		})
	}
}

func TestDeclaredAdvertStartupCheckpointsLoadedNames(t *testing.T) {
	node := newAcceptanceNode(t, "advert-start")
	runTopicCLIAsRoot(t, "add", "-config", node.configPath, writeAcceptanceDeclaration(t, "51"))
	node.start(t)
	node.waitForReady(t)
	data, err := os.ReadFile(filepath.Join(node.dataDir, "declared-adverts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Names []struct{ Manager, Service string }
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	for _, pair := range state.Names {
		if pair.Manager == "tm_neutral" && pair.Service == "ls_neutral" {
			return
		}
	}
	t.Fatalf("declaration absent from first-boot advertisement retention: %+v", state)
}

func TestDeclaredAdvertFirstUpgradeCanRefuseAnExistingDeclaration(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	f.mint()
	// Model data written by the previous release, before it wrote a
	// retention record. The advertised services survive the first new boot.
	if err := os.Remove(filepath.Join(f.root, "declared-adverts.json")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	f.write(f.file, []byte("{"))
	f.boot(0)
	f.sync()
	if f.wallet.revokes != 0 || f.deliveries != 0 {
		t.Errorf("first upgrade attempted withdrawal: %d builds, %d deliveries", f.wallet.revokes, f.deliveries)
	}
	f.assertPair(f.adv, true)
	if f.bootErr == nil || f.bootErr.Error() != "advert_retention_uninitialized" {
		t.Fatalf("first-upgrade pause missing: %v", f.bootErr)
	}
	f.assertDoctor("tm_neutral", "invalid")
}

func TestDeclaredAdvertDoesNotReplayQueuedWithdrawal(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	f.mint()
	ads, err := f.adv.FindAllAdvertisements(overlay.ProtocolSHIP)
	if err != nil || len(ads) != 1 {
		t.Fatalf("expected one SHIP advert: %d %v", len(ads), err)
	}
	tagged, err := f.adv.RevokeAdvertisements(ads)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := publication.Open(f.root, nil, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Add(tagged, overlay.ProtocolSHIP, []string{"https://tracker.example"}); err != nil {
		t.Fatal(err)
	}
	f.write(f.file, []byte("{"))
	f.boot(0)
	f.sync(true)
	if f.wallet.revokes != 1 || f.deliveries != 0 {
		t.Errorf("queued withdrawal reached a build or tracker: %d builds, %d deliveries", f.wallet.revokes, f.deliveries)
	}
	f.assertPair(f.adv, true)
}

func TestDeclaredAdvertRetentionStillWithdrawsDisabledBuiltins(t *testing.T) {
	for _, path := range []string{"legacy", "chosen"} {
		t.Run(path, func(t *testing.T) {
			f := newRetentionFixture(t, path == "chosen")
			f.boot(0)
			f.mint(
				&advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_kvstore"},
				&advertiser.AdvertisementData{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: "ls_kvstore"},
			)
			f.write(f.file, []byte("{"))
			f.boot(0)
			f.sync()
			f.assertPair(f.adv, true)
			for protocol, name := range map[overlay.Protocol]string{overlay.ProtocolSHIP: "tm_kvstore", overlay.ProtocolSLAP: "ls_kvstore"} {
				ads, err := f.adv.FindAllAdvertisements(protocol)
				if err != nil {
					t.Fatal(err)
				}
				for _, ad := range ads {
					if ad.TopicOrService == name {
						t.Errorf("disabled built-in %s advert still present", name)
					}
				}
			}
		})
	}
}

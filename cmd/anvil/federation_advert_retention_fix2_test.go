package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/syndtr/goleveldb/leveldb"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

func TestRetentionFix2ServiceFollowsNewOwner(t *testing.T) {
	for _, path := range []string{"legacy", "chosen"} {
		t.Run(path, func(t *testing.T) {
			f := newRetentionFixture(t, path == "chosen")
			f.boot(0)
			f.mint()
			f.removeFile(f.file)
			second := filepath.Join(f.dir, "tm_other.json")
			f.write(second, []byte(strings.ReplaceAll(acceptanceDeclaration("51"), "tm_neutral", "tm_other")))
			f.boot(0)
			if len(f.state.Loaded) != 1 || f.state.Loaded[0].Manager != "tm_other" {
				t.Fatalf("second owner did not load: %+v", f.state)
			}
			f.write(second, []byte("{"))
			f.boot(0)
			f.admin(http.MethodDelete, "/admin/topics/tm_neutral")
			f.sync()
			f.assertAdvert(overlay.ProtocolSHIP, "tm_neutral", false)
			f.assertAdvert(overlay.ProtocolSLAP, "ls_neutral", true)
		})
	}
}

func TestRetentionFix2AdmittedWithdrawalContinuesDelivery(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	duplicate := &advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_neutral"}
	deselected := &advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_slap"}
	f.mint(duplicate, deselected)
	f.trackerStatus = http.StatusServiceUnavailable
	f.sync(true)
	f.assertAdvert(overlay.ProtocolSHIP, "tm_neutral", true)
	f.assertAdvert(overlay.ProtocolSHIP, "tm_slap", false)
	if f.wallet.revokes != 1 || f.deliveries != 1 {
		t.Fatalf("wanted one combined withdrawal and one failed delivery, got %d builds and %d delivery attempts", f.wallet.revokes, f.deliveries)
	}
	f.boot(0)
	f.trackerStatus = http.StatusOK
	f.sync()
	pending := len(automaticTestEntries(t, automaticAdvertActions(f.adv)))
	if f.wallet.revokes != 1 || f.deliveries != 2 || pending != 0 {
		t.Fatalf("after retry: %d builds, %d delivery attempts, %d pending", f.wallet.revokes, f.deliveries, pending)
	}
}

func TestRetentionFix2PrunesAppliedIntents(t *testing.T) {
	for _, path := range []string{"legacy", "chosen"} {
		t.Run(path, func(t *testing.T) {
			f := newRetentionFixture(t, path == "chosen")
			f.boot(0)
			f.mint()
			journalPath := filepath.Join(f.root, "declared-advert-removals.json")
			var historical []operations.AdvertNames
			const entryBytes = len(`{"manager":"tm_aaa","service":"","removed":true},`)
			for i := range operations.MaxAdvertRetentionBytes / entryBytes {
				historical = append(historical, operations.AdvertNames{Manager: "tm_" + advertRecoverySuffix(i), Removed: true})
			}
			record := retentionFix2Record(t, historical)
			for len(record) > operations.MaxAdvertRetentionBytes {
				historical = historical[:len(historical)-1]
				record = retentionFix2Record(t, historical)
			}
			newIntent := operations.AdvertNames{Manager: "tm_neutral", Service: "ls_neutral", Removed: true}
			if len(retentionFix2Record(t, append(historical, newIntent))) <= operations.MaxAdvertRetentionBytes {
				t.Fatal("fixture journal has room for the new intent before pruning")
			}
			f.write(journalPath, record)
			f.sync()
			f.admin(http.MethodDelete, "/admin/topics/tm_neutral")
			f.sync()
			f.assertPair(f.adv, false)
			f.sync() // The running engine still hosts the removed declaration.
			f.assertPair(f.adv, false)
			remaining, err := operations.ReadAdvertRemovals(f.dir)
			if len(remaining) != 0 || err != nil {
				t.Fatalf("journal has %d completed intents (%v)", len(remaining), err)
			}
			retained, err := operations.ReadAdvertRetention(f.dir)
			if len(retained) != 0 || err != nil {
				t.Fatalf("checkpoint still contains the removed pair: %+v (%v)", retained, err)
			}
		})
	}
}

func TestRetentionFix2RekeyPreservesUnselectedPreviousIdentity(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	f.mint()
	previous := f.adv
	f.removeFile(f.file)
	f.removeFile(f.recordPath())
	f.rekey()
	f.boot(0)
	previous.SHIPStore, previous.SLAPStore, previous.AnvilStorage = f.ship, f.slap, f.store
	f.sync()
	pending := len(automaticTestEntries(t, automaticAdvertActions(f.adv)))
	if f.deliveries != 0 || pending != 0 || f.wallet.revokes != 0 {
		t.Fatalf("re-key initiated an advert transaction: %d builds, %d deliveries, %d pending", f.wallet.revokes, f.deliveries, pending)
	}
	f.assertPair(previous, true)
}

func TestRetentionFix2GatewaySkipsRetention(t *testing.T) {
	f := newRetentionFixture(t, false)
	f.write(f.recordPath(), []byte("{"))
	gateway := api.NewServer(api.ServerConfig{AuthToken: "retention-token", Admin: api.AdminConfig{
		TopicDir: f.dir, TopicsEnabled: false, AdvertRetentionBootError: true,
	}}).Handler()
	req := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
	req.Header.Set("X-Anvil-Auth", "retention-token")
	res := httptest.NewRecorder()
	gateway.ServeHTTP(res, req)
	if res.Code != http.StatusOK || strings.Contains(res.Body.String(), doctor.DeclaredAdvertRetentionID) {
		t.Fatalf("gateway doctor returned a retention row, HTTP %d", res.Code)
	}
}

func TestRetentionFix2DoctorFallsBackForOlderAPI(t *testing.T) {
	f := newRetentionFixture(t, false)
	f.write(f.recordPath(), []byte("{"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/doctor" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"checks":[],"results":[]}`)
	}))
	t.Cleanup(server.Close)
	node := newAcceptanceNode(t, "retention-doctor-older-api")
	node.rewriteConfig(t, func(raw string) string {
		raw = replaceConfigValue(t, raw, "node", "data_dir", `"`+f.root+`"`)
		raw = replaceConfigValue(t, raw, "node", "api_listen", `"`+strings.TrimPrefix(server.URL, "http://")+`"`)
		return setOrInsertConfigValue(t, raw, "api", "auth_token", `"retention-token"`)
	})
	out := runRetentionHelper(t, "doctor-json", node.configPath)
	var report struct {
		Rows []doctor.Result `json:"advertisement_retention"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode doctor report: %v", err)
	}
	if len(report.Rows) != 1 || report.Rows[0].Fields["refusal_code"] != operations.AdvertRetentionUnavailable {
		t.Fatalf("missing disk retention warning: %+v", report.Rows)
	}
}

func TestRetentionFix2BootRecoveryBoundsDistinctNames(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	identity := shipTestIdentity(t, f.wallet)
	cfg := &v3engine.Config{SHIPStorage: f.ship, SLAPStorage: f.slap, HostingURL: retentionDomain}
	insert := func(index int, name string) {
		t.Helper()
		if err := f.ship.StoreSHIPRecord(t.Context(), fmt.Sprintf("%064x", index), 0, identity, retentionDomain, name); err != nil {
			t.Fatal(err)
		}
	}
	const duplicateCount = 7000
	for i := range duplicateCount {
		insert(i, "tm_duplicate")
	}
	names, err := recoverAdvertNames(cfg, f.eng, identity)
	if err != nil || len(names) != 1 || names[0].Manager != "tm_duplicate" {
		t.Fatalf("duplicate outpoints used recovery capacity: %d names, %v", len(names), err)
	}
	for i := range 4000 {
		insert(duplicateCount+i, "tm_"+strings.Repeat("a", 40)+advertRecoverySuffix(i))
	}
	slapDB, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "slap"), nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SLAPStorage = federation.NewSLAPStorage(slapDB)
	if err := slapDB.Close(); err != nil {
		t.Fatal(err)
	}
	names, err = recoverAdvertNames(cfg, f.eng, identity)
	if len(names) != 0 || err == nil || err.Error() != operations.AdvertRetentionUnavailable {
		t.Fatalf("oversized recovery returned %d names, error %v", len(names), err)
	}
}

func advertRecoverySuffix(index int) string {
	return string([]byte{'a' + byte(index/676%26), 'a' + byte(index/26%26), 'a' + byte(index%26)})
}

func retentionFix2Record(t *testing.T, names []operations.AdvertNames) []byte {
	t.Helper()
	namesJSON, err := json.Marshal(names)
	if err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(struct {
		Version  int               `json:"version"`
		Names    json.RawMessage   `json:"names"`
		Checksum [sha256.Size]byte `json:"checksum"`
	}{1, namesJSON, sha256.Sum256(namesJSON)})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func TestRetentionFirstUpgradeBindsRefusedPair(t *testing.T) {
	for _, path := range []string{"legacy", "chosen"} {
		t.Run(path, func(t *testing.T) {
			f := newRetentionFixture(t, path == "chosen")
			f.boot(0)
			f.mint()
			for _, file := range []string{"declared-adverts.json", "declared-advert-removals.json"} {
				if err := os.Remove(filepath.Join(f.root, file)); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			f.write(f.file, []byte(strings.Replace(acceptanceDeclaration("51"), "{", `{"future_field":true,`, 1)))
			f.boot(0)
			if len(f.state.Refused) != 1 {
				t.Fatal("boot did not refuse the declaration")
			}
			f.sync()
			f.assertPair(f.adv, true)
			f.admin(http.MethodDelete, "/admin/topics/tm_neutral")
			f.sync()
			f.assertPair(f.adv, false)
		})
	}
}

func TestRetentionFirstUpgradeHoldsUnreadablePair(t *testing.T) {
	for _, path := range []string{"legacy", "chosen"} {
		t.Run(path, func(t *testing.T) {
			f := newRetentionFixture(t, path == "chosen")
			f.boot(0)
			f.mint()
			for _, file := range []string{"declared-adverts.json", "declared-advert-removals.json"} {
				f.removeFile(filepath.Join(f.root, file))
			}
			f.write(f.file, []byte("{"))
			f.boot(0)
			f.sync()
			req := httptest.NewRequest(http.MethodDelete, "/admin/topics/tm_neutral", nil)
			req.Header.Set("X-Anvil-Auth", "retention-token")
			res := httptest.NewRecorder()
			f.doctorServer().ServeHTTP(res, req)
			if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "repair the declaration") {
				t.Errorf("ambiguous removal = %d %s", res.Code, res.Body)
			}
			f.sync()
			f.assertPair(f.adv, true)
			if _, err := os.Stat(f.file); err != nil {
				t.Errorf("declaration was removed: %v", err)
			}
			f.boot(0)
			f.sync()
			f.assertPair(f.adv, true)
			warning := f.admin(http.MethodGet, "/admin/doctor").Body.String()
			if !strings.Contains(warning, "repair advertisement retention") {
				t.Errorf("doctor did not advise repair: %s", warning)
			}
		})
	}
}

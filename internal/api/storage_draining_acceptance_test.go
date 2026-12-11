package api

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/doctor"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// Refusals must happen before either the payment gate or the node wallet can
// create work.  Use a priced fixture so this also covers the gate-present path.
func TestStorageDrainingRefusalMatrixBeforeCharge(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	_, operatorURL := uploadStorageObject(t, f, []byte("operator renewal"))
	_, customerHex, customer := newKeyWallet(t)
	customerData := []byte("customer renewal")
	putStorageFile(t, f.store, customerHex, "text/plain", customerData, 60)
	f.srv.setStorageDraining(true)

	beforeCreate, beforePaid := f.wallet.createCalls.Load(), len(f.wallet.internalized())
	before := f.store.Status()
	for _, tc := range []struct {
		name   string
		caller sdkwallet.Interface
		path   string
		body   map[string]any
	}{
		{"customer upload", customer, "/upload", map[string]any{"fileSize": 1, "retentionPeriod": 60}},
		{"admin upload", f.operator, "/admin/storage/upload", map[string]any{"fileSize": 1, "retentionPeriod": 60, "sha256": strings.Repeat("0", 64)}},
		{"customer renew", customer, "/renew", map[string]any{"uhrpUrl": storageTestURL(t, customerData), "additionalMinutes": 60}},
		{"operator renew", f.operator, "/renew", map[string]any{"uhrpUrl": operatorURL, "additionalMinutes": 60}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, answer := storageAuthFetch(t, f, tc.caller, http.MethodPost, tc.path, tc.body)
			if status != http.StatusForbidden || answer["code"] != "ERR_STORAGE_DRAINING" {
				t.Fatalf("%s = %d %#v", tc.name, status, answer)
			}
			after := f.store.Status()
			if f.wallet.createCalls.Load() != beforeCreate || len(f.wallet.internalized()) != beforePaid ||
				after.Reserved != before.Reserved || after.FileCount != before.FileCount {
				t.Fatalf("%s created work: wallet=%d payments=%d storage=%+v", tc.name, f.wallet.createCalls.Load(), len(f.wallet.internalized()), after)
			}
		})
	}
}

func TestStorageDrainingHonorsReservationsReadsExpiryAndAdvertRetry(t *testing.T) {
	f := newStorageUploadFixture(t)
	data := []byte("reservation accepted before draining")
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": len(data), "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatalf("issue upload = %d %#v", status, issued)
	}
	f.srv.setStorageDraining(true)
	if put := storageDirectPut(t, f, issued["uploadURL"].(string), data); put.Code != http.StatusOK {
		t.Fatalf("pre-drain reservation PUT = %d %s", put.Code, put.Body.String())
	}
	objects, _, err := f.store.List("", false, 10)
	if err != nil || len(objects) != 1 || objects[0].AdvertOutpoint == "" {
		t.Fatalf("PUT did not commit and advertise: %+v %v", objects, err)
	}
	object := objects[0]
	full := storageRequest(t, f.srv, http.MethodGet, "/cdn/"+object.ID, "", nil)
	ranged := storageRequest(t, f.srv, http.MethodGet, "/cdn/"+object.ID, "", map[string]string{"Range": "bytes=0-10"})
	if full.Code != http.StatusOK || full.Body.String() != string(data) || ranged.Code != http.StatusPartialContent || ranged.Body.String() != string(data[:11]) {
		t.Fatalf("draining reads full=%d/%q range=%d/%q", full.Code, full.Body.String(), ranged.Code, ranged.Body.String())
	}
	url := storageTestURL(t, data)
	if status, answer := storageAuthFetch(t, f, f.operator, http.MethodGet, "/find?uhrpUrl="+url, nil); status != http.StatusOK || answer["status"] != "success" {
		t.Fatalf("find while draining = %d %#v", status, answer)
	}
	if status, answer := storageAuthFetch(t, f, f.operator, http.MethodGet, "/list", nil); status != http.StatusOK || answer["status"] != "success" {
		t.Fatalf("list while draining = %d %#v", status, answer)
	}
	f.clock.Advance(61 * time.Minute)
	if deleted, err := f.store.ExpireObjects(); err != nil || deleted != 1 || f.store.Status().FileCount != 0 {
		t.Fatalf("expiry while draining = deleted %d err %v status %+v", deleted, err, f.store.Status())
	}

	var fail atomic.Bool
	fail.Store(true)
	retrying := newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if fail.Load() {
				return errors.New("submit unavailable")
			}
			return next(ctx, tagged)
		}
	})
	retryData := []byte("advert retry while draining")
	status, issued = storageAuthFetch(t, retrying, retrying.operator, http.MethodPost, "/upload", map[string]any{"fileSize": len(retryData), "retentionPeriod": 60})
	if status != http.StatusOK || storageDirectPut(t, retrying, issued["uploadURL"].(string), retryData).Code != http.StatusInternalServerError {
		t.Fatalf("setup pending advert = %d %#v", status, issued)
	}
	retrying.srv.setStorageDraining(true)
	fail.Store(false)
	// The failed PUT woke the store's own retry loop, which may hold the
	// advert lock; a busy object is skipped, so retry until it settles.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := retrying.store.RetryAdvertisements(context.Background(), retrying.srv.storageInstalled().advertiser); err != nil {
			t.Fatalf("retry while draining = %v", err)
		}
		got := retrying.store.Status()
		if got.PendingAdverts == 0 && got.FileCount == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("retry did not finish while draining: %+v", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStorageDrainingDiscoveryStatusAndDoctor(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	obj, _ := uploadStorageObject(t, f, []byte("status object"))
	f.srv.setStorageDraining(true)

	manifestStore, _ := newStorageTestStore(t, nil)
	manifestServer := testServer(t)
	manifestOptions := manifestStore.Options()
	manifestOptions.Draining = true
	manifestServer.SetStorage(manifestStore, manifestOptions)
	services := manifestServices(t, manifestServer)
	for name, service := range services {
		state, _ := service["state"].(string)
		if name != "storage" && state != "on" && state != "off" {
			t.Fatalf("service %s state = %q", name, state)
		}
	}
	storageService := services["storage"]
	if storageService["enabled"] != false || storageService["state"] != "draining" || storageService["download"] == nil {
		t.Fatalf("draining storage service = %#v", storageService)
	}
	for _, key := range []string{"quote", "upload", "renew", "max_object_bytes", "min_retention_minutes", "max_retention_minutes", "price_per_gb_month_sats"} {
		if storageService[key] != nil {
			t.Fatalf("draining storage leaked %s: %#v", key, storageService)
		}
	}
	for _, path := range []string{"POST /upload", "POST /renew"} {
		if _, found := discoveryEndpoints(t, f.srv)[path]; found {
			t.Fatalf("draining catalog lists %s", path)
		}
	}

	status, capacity := storageAuthFetch(t, f, f.operator, http.MethodGet, "/admin/storage", nil)
	if status != http.StatusOK {
		t.Fatalf("admin storage = %d %#v", status, capacity)
	}
	if capacity["draining"] != true || capacity["draining_reason"] != "setting" || capacity["file_count"] != float64(1) || capacity["last_expiry"] != float64(obj.Expiry) {
		t.Fatalf("draining capacity = %#v", capacity)
	}
	draining := doctorResultByID(t, f.srv.adminDoctorStorageResults(), "storage.draining")
	if draining.Status != doctor.StatusOK || draining.Fields["files"] != 1 || draining.Fields["last_expiry"] != obj.Expiry || draining.Fields["reason"] != "setting" {
		t.Fatalf("draining doctor result = %+v", draining)
	}

	f.srv.setStorageDraining(false)
	// Not draining: no reason field, since the doctor schema refuses an empty string.
	if resumed := doctorResultByID(t, f.srv.adminDoctorStorageResults(), "storage.draining"); resumed.Status != doctor.StatusOK || resumed.Fields["reason"] != nil {
		t.Fatalf("resumed doctor result = %+v", resumed)
	}
	for _, path := range []string{"POST /upload", "POST /renew"} {
		if _, found := discoveryEndpoints(t, f.srv)[path]; !found {
			t.Fatalf("resumed catalog omitted %s", path)
		}
	}
	disabled := f.store.Options()
	disabled.Enabled = false
	f.srv.SetStorage(f.store, disabled)
	status, capacity = storageAuthFetch(t, f, f.operator, http.MethodGet, "/admin/storage", nil)
	if status != http.StatusOK || capacity["draining"] != true || capacity["draining_reason"] != "disabled_with_files" ||
		capacity["file_count"] != float64(1) || capacity["last_expiry"] != float64(obj.Expiry) {
		t.Fatalf("disabled-with-files capacity = %d %#v", status, capacity)
	}
	draining = doctorResultByID(t, f.srv.adminDoctorStorageResults(), "storage.draining")
	if draining.Fields["reason"] != "disabled_with_files" || draining.Fields["files"] != 1 || draining.Fields["last_expiry"] != obj.Expiry {
		t.Fatalf("disabled-with-files doctor result = %+v", draining)
	}
}

func TestStorageDrainingPersistsAcrossRestartAndResumes(t *testing.T) {
	settingsStore, basePath, dataDir := newAdminSettingsStore(t, nil, "", "")
	if _, err := settingsStore.SetAssignment("storage.draining=true", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	newFixture := func(store *settings.Store) *storageUploadFixture {
		return newStorageUploadFixtureWithServer(t, nil, nil, func(cfg *ServerConfig) {
			cfg.Admin.Settings = store
			cfg.Admin.SettingsOverlayFile = filepath.Join(dataDir, settings.OverlayFileName)
		})
	}
	first := newFixture(settingsStore)
	first.srv.PollAdminOperatorKeys()
	if !first.srv.storageDraining() {
		t.Fatal("first process did not apply persisted draining")
	}

	reopened := settings.NewStore(basePath, config.Config{}, func(raw []byte) (any, error) { return config.Parse(raw) })
	second := newFixture(reopened)
	obj, url := uploadStorageObject(t, second, []byte("renew after resume"))
	second.srv.PollAdminOperatorKeys()
	if !second.srv.storageDraining() {
		t.Fatal("restarted process did not reload draining overlay")
	}
	if status, answer := storageAuthFetch(t, second, second.operator, http.MethodPost, "/upload", map[string]any{"fileSize": 1, "retentionPeriod": 60}); status != http.StatusForbidden || answer["code"] != "ERR_STORAGE_DRAINING" {
		t.Fatalf("restarted upload refusal = %d %#v", status, answer)
	}
	if _, _, answer := renewFetch(t, second, second.operator, url, 60); answer["code"] != "ERR_STORAGE_DRAINING" {
		t.Fatalf("restarted renew refusal = %#v", answer)
	}
	if _, err := reopened.SetAssignment("storage.draining=false", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	second.srv.PollAdminOperatorKeys()
	if status, answer := storageAuthFetch(t, second, second.operator, http.MethodPost, "/upload", map[string]any{"fileSize": 1, "retentionPeriod": 60}); status != http.StatusOK || answer["uploadURL"] == "" {
		t.Fatalf("resumed upload = %d %#v", status, answer)
	}
	if status, _, answer := renewFetch(t, second, second.operator, url, 60); status != http.StatusOK || answer["newExpiryTime"].(float64) <= float64(obj.Expiry) {
		t.Fatalf("resumed renew = %d %#v", status, answer)
	}
}

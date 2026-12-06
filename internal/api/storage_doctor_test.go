package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/storage"
)

// The doctor's storage checks: storage.cap_exceeds_disk warns when the cap is
// more than free disk plus stored bytes, storage.floor_reached warns when free
// disk less reservations is at or under the floor. Both are absent with
// storage off, and both pass the doctor manifest's field schema in a real
// /admin/doctor report.
func TestAdminDoctorStorageResults(t *testing.T) {
	srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.PublicURL = "https://node.invalid" })
	if results := srv.adminDoctorStorageResults(); results != nil {
		t.Fatalf("storage off: %+v, want none", results)
	}
	var free atomic.Int64
	free.Store(100 * storageTestGiB)
	store, _ := newStorageTestStore(t, func(o *storage.Options) {
		o.FreeBytes = func(string) (int64, error) { return free.Load(), nil }
	})
	srv.SetStorage(store, store.Options())
	stored := putStorageFile(t, store, "02aa", "", []byte("stored bytes"), 60)
	if _, err := store.Reserve(40, 60, time.Hour); err != nil {
		t.Fatal(err)
	}

	check := func(what string, wantCap, wantFloor doctor.Status, capFields, floorFields map[string]any) {
		t.Helper()
		results := srv.adminDoctorStorageResults()
		capResult := doctorResultByID(t, results, "storage.cap_exceeds_disk")
		floorResult := doctorResultByID(t, results, "storage.floor_reached")
		publicResult := doctorResultByID(t, results, "storage.public_url_missing")
		if capResult.Status != wantCap || floorResult.Status != wantFloor {
			t.Fatalf("%s: cap %s floor %s, want %s %s", what, capResult.Status, floorResult.Status, wantCap, wantFloor)
		}
		if publicResult.Status != doctor.StatusOK {
			t.Fatalf("%s: public URL result = %+v", what, publicResult)
		}
		for k, v := range capFields {
			if capResult.Fields[k] != v {
				t.Fatalf("%s: cap field %s = %v, want %v", what, k, capResult.Fields[k], v)
			}
		}
		for k, v := range floorFields {
			if floorResult.Fields[k] != v {
				t.Fatalf("%s: floor field %s = %v, want %v", what, k, floorResult.Fields[k], v)
			}
		}
		report := storageRequest(t, srv, http.MethodGet, "/admin/doctor", "", map[string]string{"Authorization": "Bearer test-token"})
		var body struct {
			Results []doctor.Result `json:"results"`
		}
		if err := json.Unmarshal(report.Body.Bytes(), &body); report.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: /admin/doctor = %d %v", what, report.Code, err)
		}
		for id, want := range map[string]doctor.Status{"storage.cap_exceeds_disk": wantCap, "storage.floor_reached": wantFloor, "storage.public_url_missing": doctor.StatusOK} {
			got := doctorResultByID(t, body.Results, id)
			if got.Status != want || got.Code != "" || got.Section != "storage" {
				t.Fatalf("%s: report %s = %+v, want status %s with valid fields", what, id, got, want)
			}
		}
	}

	check("healthy", doctor.StatusOK, doctor.StatusOK,
		map[string]any{"max_bytes": int64(10 << 20), "limit_bytes": 100*storageTestGiB + stored.Size},
		map[string]any{"free_bytes": 100*storageTestGiB - 40, "floor_bytes": 5 * storageTestGiB})

	free.Store(1 << 20) // 1 MiB free: under the 10 MiB cap and under the floor
	check("small disk", doctor.StatusWarn, doctor.StatusWarn,
		map[string]any{"max_bytes": int64(10 << 20), "limit_bytes": int64(1<<20) + stored.Size},
		map[string]any{"free_bytes": int64(1<<20) - 40})

	free.Store(5*storageTestGiB + 40) // free less the reservation is exactly the floor
	check("at the floor", doctor.StatusOK, doctor.StatusWarn, nil,
		map[string]any{"free_bytes": 5 * storageTestGiB, "floor_bytes": 5 * storageTestGiB})

	free.Store(10) // less than the reservation: free_bytes stays non-negative
	check("under the reservation", doctor.StatusWarn, doctor.StatusWarn, nil, map[string]any{"free_bytes": int64(0)})
}

func TestAdminDoctorWarnsForLegacyStorageWithoutPublicURL(t *testing.T) {
	srv := testServer(t)
	store, _ := newStorageTestStore(t, nil)
	srv.SetStorage(store, store.Options())
	result := doctorResultByID(t, srv.adminDoctorStorageResults(), "storage.public_url_missing")
	if result.Status != doctor.StatusWarn {
		t.Fatalf("public URL result = %+v, want warn", result)
	}
}

// PATCH /admin/settings refuses a storage cap the data dir's disk cannot
// hold, and takes one it can.
func TestAdminStorageSettingsPatchRefusesCapOverDisk(t *testing.T) {
	store, _, dataDir := newAdminSettingsStore(t, nil, "", "")
	store.WithWriteCheck(storage.SettingsWriteCheck)
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
	t.Cleanup(srv.Close)
	missingURL := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"storage.enabled":true,"storage.max_bytes":1048576}}`)
	if missingURL.Code != http.StatusBadRequest {
		t.Fatalf("storage without public URL = %d %s", missingURL.Code, missingURL.Body.String())
	}
	publicURL := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"node.public_url":"https://node.invalid"}}`)
	if publicURL.Code != http.StatusOK {
		t.Fatalf("public URL = %d %s", publicURL.Code, publicURL.Body.String())
	}

	huge := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"storage.enabled":true,"storage.max_bytes":562949953421312}}`) // 512 TiB
	if huge.Code != http.StatusBadRequest || !strings.Contains(huge.Body.String(), "storage.max_bytes") {
		t.Fatalf("cap over the disk = %d %s, want 400 naming the key", huge.Code, huge.Body.String())
	}
	if overlay, err := os.ReadFile(filepath.Join(dataDir, settings.OverlayFileName)); err == nil && strings.Contains(string(overlay), "max_bytes") {
		t.Fatalf("a refused cap was written: %q", overlay)
	}
	small := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"storage.enabled":true,"storage.max_bytes":1048576}}`)
	if small.Code != http.StatusOK {
		t.Fatalf("1 MiB cap = %d %s, want 200", small.Code, small.Body.String())
	}
	// A cap with storage off is not a disk claim; turning storage on later is
	// checked then.
	off := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"storage.enabled":false,"storage.max_bytes":562949953421312}}`)
	if off.Code != http.StatusOK {
		t.Fatalf("cap with storage off = %d %s, want 200", off.Code, off.Body.String())
	}
	on := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"storage.enabled":true}}`)
	if on.Code != http.StatusBadRequest {
		t.Fatalf("enabling with a cap over the disk = %d %s, want 400", on.Code, on.Body.String())
	}
}

// PATCH /admin/settings takes the storage price, 0 included, and refuses a
// negative one naming the key.
func TestAdminStorageSettingsPatchTakesPrice(t *testing.T) {
	store, _, _ := newAdminSettingsStore(t, nil, "", "")
	store.WithWriteCheck(storage.SettingsWriteCheck)
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
	t.Cleanup(srv.Close)
	ok := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"storage.price_per_gb_month_sats":0}}`)
	if ok.Code != http.StatusOK {
		t.Fatalf("price 0 = %d %s, want 200", ok.Code, ok.Body.String())
	}
	bad := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"storage.price_per_gb_month_sats":-1}}`)
	if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), "price_per_gb_month_sats") {
		t.Fatalf("negative price = %d %s, want 400 naming the key", bad.Code, bad.Body.String())
	}
}

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/storage"
)

// `anvil doctor` prints the Storage section from the node's own
// storage.cap_exceeds_disk and storage.floor_reached results, and the
// structured report carries both.
func TestCLIDoctorStorageSection(t *testing.T) {
	cfg := &config.Config{}
	cfg.API.AuthToken = "token"
	if output := captureStdout(t, func() { doctorStorageChecks(cfg, false) }); !strings.Contains(output, "storage: off") {
		t.Fatalf("storage off output = %q", output)
	}
	cfg.Storage.Enabled = true
	if output := captureStdout(t, func() { doctorStorageChecks(cfg, false) }); !strings.Contains(output, "storage: API not answering") {
		t.Fatalf("API down output = %q", output)
	}

	var free atomic.Int64
	free.Store(100 << 30)
	store, err := storage.Open(storage.Options{
		Dir: filepath.Join(t.TempDir(), storage.DirName), Enabled: true,
		MaxBytes: 10 << 20, MinFreeBytes: 5 << 30, MaxObjectBytes: 1 << 20, MinRetentionMinutes: 60, MaxRetentionMinutes: 600,
		FreeBytes: func(string) (int64, error) { return free.Load(), nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	server := api.NewServer(api.ServerConfig{AuthToken: "token", PublicURL: "https://node.invalid"})
	t.Cleanup(server.Close)
	server.SetStorage(store, store.Options())
	original := doctorReportAdminGet
	doctorReportAdminGet = func(_ string, token string) map[string]interface{} {
		req := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
		req.Header.Set("X-Anvil-Auth", token)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, req)
		var response map[string]interface{}
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &response) != nil {
			return nil
		}
		return response
	}
	t.Cleanup(func() { doctorReportAdminGet = original })

	var issues int
	output := captureStdout(t, func() { issues = doctorStorageChecks(cfg, true) })
	if issues != 0 || !strings.Contains(output, "storage cap 10.0M fits the disk") || !strings.Contains(output, "free disk 100.0G is above the storage floor 5.0G") || !strings.Contains(output, "storage public HTTPS URL is configured") {
		t.Fatalf("healthy storage: issues=%d output=%q", issues, output)
	}
	if !strings.Contains(output, "✓ storage is selling (storage.draining = false): 0 files stored") {
		t.Fatalf("not draining line: output=%q", output)
	}
	// This store charges nothing: the doctor notes the operator's subsidy as a
	// passing line, with no warning anywhere in a healthy section.
	if !strings.Contains(output, "✓ storage price is 0 sats per GB-month") || strings.Contains(output, "⚠") {
		t.Fatalf("subsidized storage note: output=%q", output)
	}
	free.Store(1 << 20)
	output = captureStdout(t, func() { issues = doctorStorageChecks(cfg, true) })
	if issues != 0 || !strings.Contains(output, "storage cap 10.0M is more than this disk can hold (1.0M free plus stored)") ||
		!strings.Contains(output, "free disk 1.0M is at or under the storage floor 5.0G: every upload is refused") {
		t.Fatalf("small disk: issues=%d output=%q", issues, output)
	}

	statuses := map[string]doctor.Status{}
	for _, result := range doctorReportRegisteredHealth(cfg, doctor.Inputs{}) {
		if strings.HasPrefix(result.ID, "storage.") {
			statuses[result.ID] = result.Status
		}
	}
	if statuses["storage.cap_exceeds_disk"] != doctor.StatusWarn || statuses["storage.floor_reached"] != doctor.StatusWarn || statuses["storage.public_url_missing"] != doctor.StatusOK || statuses["storage.price_zero"] != doctor.StatusOK {
		t.Fatalf("structured report storage results = %v", statuses)
	}
}

// The draining check prints its reason, file count and last expiry. A node
// with storage disabled is still asked, so files it still owes are reported
// instead of "storage: off".
func TestCLIDoctorStorageDraining(t *testing.T) {
	original := doctorReportAdminGet
	t.Cleanup(func() { doctorReportAdminGet = original })
	respond := func(results ...doctor.Result) {
		doctorReportAdminGet = func(string, string) map[string]interface{} {
			if results == nil {
				return nil
			}
			encoded, _ := json.Marshal(map[string]any{"results": results})
			var response map[string]interface{}
			_ = json.Unmarshal(encoded, &response)
			return response
		}
	}
	draining := func(reason string, files int, lastExpiry int64) doctor.Result {
		return doctor.Result{Section: "storage", ID: "storage.draining", Status: doctor.StatusOK,
			Fields: map[string]any{"files": files, "last_expiry": lastExpiry, "reason": reason}}
	}
	cfg := &config.Config{}
	cfg.Storage.Enabled = true

	respond(draining("setting", 2, 1767225600))
	if output := captureStdout(t, func() { doctorStorageChecks(cfg, true) }); !strings.Contains(output,
		"✓ storage is draining (storage.draining = true): no new files or renewals; 2 files served until the last expires at 2026-01-01T00:00:00Z") {
		t.Fatalf("setting drain output = %q", output)
	}

	cfg.Storage.Enabled = false
	respond(draining("disabled_with_files", 1, 1767225600))
	output := captureStdout(t, func() { doctorStorageChecks(cfg, true) })
	if strings.Contains(output, "storage: off") || !strings.Contains(output,
		"✓ storage is draining (storage.enabled = false with files still owed): 1 files served until the last expires at 2026-01-01T00:00:00Z") {
		t.Fatalf("disabled with files output = %q", output)
	}
	respond(doctor.Result{Section: "good_neighbour", ID: "good_neighbour.example", Status: doctor.StatusOK})
	if output := captureStdout(t, func() { doctorStorageChecks(cfg, true) }); !strings.Contains(output, "storage: off") {
		t.Fatalf("disabled without store output = %q", output)
	}
	respond()
	if output := captureStdout(t, func() { doctorStorageChecks(cfg, true) }); !strings.Contains(output, "storage: off") {
		t.Fatalf("disabled, report unavailable output = %q", output)
	}
}

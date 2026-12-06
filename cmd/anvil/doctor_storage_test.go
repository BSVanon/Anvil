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
	if output := captureStdout(t, func() { doctorStorageChecks(cfg, true) }); !strings.Contains(output, "storage: off") {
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

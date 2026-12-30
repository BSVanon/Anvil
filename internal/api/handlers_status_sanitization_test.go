package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/health"
)

func TestStatusHidesHeaderSyncErrorPath(t *testing.T) {
	const rawError = "open /var/lib/node/headers/CURRENT: permission denied"
	srv := testServer(t)
	srv.headerSyncStatus = func() headers.SyncStats {
		return headers.SyncStats{LastError: rawError}
	}

	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "/var/lib/node") {
		t.Fatalf("status exposed a filesystem path: %s", w.Body.String())
	}

	var response struct {
		Headers struct {
			Sync headers.SyncStats `json:"sync"`
		} `json:"headers"`
	}
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if got, want := response.Headers.Sync.LastError, "storage read error (see the node log)"; got != want {
		t.Fatalf("last_error = %q, want %q", got, want)
	}
}

func TestStatusHidesOverlayLookupErrorPath(t *testing.T) {
	const rawError = "open /var/lib/anvil/x: denied"
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)
	health.Default.RecordLookupError("tm_test", errors.New(rawError))

	srv := testServer(t)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if strings.Contains(w.Body.String(), rawError) || strings.Contains(w.Body.String(), "/var/lib/anvil") {
		t.Fatalf("status exposed the lookup error detail: %s", w.Body.String())
	}

	var response struct {
		Overlay health.Snapshot `json:"overlay_health"`
	}
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	got := response.Overlay.ByTopic["tm_test"]
	if got.LastError != "lookup indexing failed" || got.LastErrorAt == 0 {
		t.Fatalf("overlay health = %+v, want fixed error with timestamp", got)
	}
	if response.Overlay.Total != 1 || response.Overlay.RecentTotal != 1 {
		t.Fatalf("overlay counters changed: %+v", response.Overlay)
	}
}

func TestStatusReportsDeclaredReindexSuggestionCount(t *testing.T) {
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)
	health.Default.SetDeclaredReindexSuggested([]string{"tm_boot"})
	health.Default.SuggestDeclaredReindex("tm_live")

	srv := testServer(t)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	var response struct {
		Overlay struct {
			DeclaredReindexCount int `json:"declared_reindex_suggested"`
		} `json:"overlay_health"`
	}
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.Overlay.DeclaredReindexCount != 2 || strings.Contains(w.Body.String(), "tm_boot") || strings.Contains(w.Body.String(), "tm_live") {
		t.Fatalf("unexpected public reindex suggestion: %s", w.Body.String())
	}
}

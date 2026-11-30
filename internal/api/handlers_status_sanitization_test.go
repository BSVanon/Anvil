package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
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

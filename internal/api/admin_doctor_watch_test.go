package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
)

func TestWatchDoctorOperatorOnlyAndPublicGolden(t *testing.T) {
	const host = "private-watch.example"
	var watchRows []doctor.Result
	store, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := NewServer(ServerConfig{AuthToken: "test-token", HeaderStore: store, Admin: AdminConfig{
		WatchDoctor: func() []doctor.Result { return watchRows },
	}})
	t.Cleanup(srv.Close)
	request := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	type response struct {
		code int
		body string
	}
	baseline := make(map[string]response)
	for _, path := range []string{"/status", "/stats", "/mesh/status"} {
		rec := request(path, "")
		baseline[path] = response{rec.Code, rec.Body.String()}
	}

	watchRows = []doctor.Result{
		doctor.WatchSiteVersion(host, "new_version", doctor.AlertKey("site", host), 7, 2, true, "state_unwritten"),
		doctor.WatchSiteVersion("cut.example", "unavailable", doctor.AlertKey("site", "cut.example"), 0, 0, false, "not_tracked"),
		doctor.WatchSiteConfig(host, "header_dropped", 7, 2),
		doctor.WatchSiteConfig("cut.example", "not_tracked", 0, 0),
	}
	report, _ := srv.collectAdminDoctor(t.Context(), false)
	seen := 0
	for _, row := range report.Results {
		if row.ID == doctor.WatchSiteConfigID {
			seen++
			code, status := "not_tracked", doctor.StatusSkipped
			if row.Fields["host"] == host {
				code, status = "header_dropped", doctor.StatusFail
			}
			if row.Status != status || row.Fields["code"] != code || len(row.Fields) != 5 {
				t.Fatalf("site config row = %+v", row)
			}
		}
		if row.ID == doctor.WatchSiteVersionID {
			seen++
			switch row.Fields["host"] {
			case host:
				if row.Status != doctor.StatusWarn || row.Code != "state_unwritten" || len(row.Fields) != 6 {
					t.Fatalf("watched row = %+v", row)
				}
			case "cut.example":
				if row.Status != doctor.StatusSkipped || row.Code != "not_tracked" {
					t.Fatalf("unavailable row = %+v", row)
				}
			default:
				t.Fatalf("unexpected watched row = %+v", row)
			}
		}
	}
	if seen != 4 {
		t.Fatalf("got %d watched rows", seen)
	}
	scoped, _ := srv.collectAdminDoctor(t.Context(), true)
	for _, row := range scoped.Results {
		if row.ID == doctor.WatchSiteVersionID || row.ID == doctor.WatchSiteConfigID {
			t.Fatal("scoped doctor exposed a watched row")
		}
	}
	if rec := request("/admin/doctor", ""); rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), host) {
		t.Fatal("unauthenticated doctor exposed the watched host")
	}
	if rec := request("/admin/doctor", "test-token"); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), host) || !strings.Contains(rec.Body.String(), doctor.WatchSiteConfigID) {
		t.Fatalf("operator doctor did not return watch results: %d", rec.Code)
	}
	for path, want := range baseline {
		rec := request(path, "")
		if got := (response{rec.Code, rec.Body.String()}); got != want {
			t.Fatalf("%s changed: got %+v, want %+v", path, got, want)
		}
	}
}

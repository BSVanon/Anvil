package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func adminDoctorRows(t *testing.T, srv *Server) []doctor.Result {
	t.Helper()
	recorder := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Results []doctor.Result `json:"results"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response.Results
}

// Row 926a: GET /admin/doctor reports stored BEEF a read could not decode.
func TestAdminDoctorReportsUnreadableStoredBEEF(t *testing.T) {
	unreadable := 0
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{StoredBEEFUnreadable: func() int { return unreadable }}})
	row := doctorResultByID(t, adminDoctorRows(t, srv), "overlay.stored_beef")
	if row.Status != doctor.StatusOK || row.Fields["count"] != float64(0) {
		t.Fatalf("clean store row = %#v", row)
	}
	unreadable = 3
	row = doctorResultByID(t, adminDoctorRows(t, srv), "overlay.stored_beef")
	if row.Status != doctor.StatusWarn || row.Fields["count"] != float64(3) {
		t.Fatalf("unreadable row = %#v", row)
	}
}

func TestAdminDoctorStoredBEEFSkippedWithoutOverlayStorage(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token"})
	row := doctorResultByID(t, adminDoctorRows(t, srv), "overlay.stored_beef")
	if row.Status != doctor.StatusSkipped || row.Code != doctor.CodeNotApplicable {
		t.Fatalf("row without overlay storage = %#v", row)
	}
}

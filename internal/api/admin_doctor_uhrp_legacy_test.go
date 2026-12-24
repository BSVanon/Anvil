package api

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// overlay.uhrp_legacy is an info row: always ok, counting current legacy
// submits admitted since start, with a plain-words summary once any arrived.
func TestAdminDoctorUHRPLegacyRowIsInfoOnly(t *testing.T) {
	count := 0
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{UHRPLegacySubmits: func() int { return count }}})
	row := doctorResultByID(t, adminDoctorRows(t, srv), "overlay.uhrp_legacy")
	if row.Status != doctor.StatusOK || row.Fields["legacy_submits"] != float64(0) || row.Summary != "check passed" {
		t.Fatalf("no legacy submit: row = %#v", row)
	}
	count = 7
	row = doctorResultByID(t, adminDoctorRows(t, srv), "overlay.uhrp_legacy")
	if row.Status != doctor.StatusOK || row.Fields["legacy_submits"] != float64(7) {
		t.Fatalf("with legacy submits the row must stay ok with the count: %#v", row)
	}
	if row.Summary != "an app still sends legacy UHRP adverts; they will be refused from v4" {
		t.Fatalf("summary = %q", row.Summary)
	}
}

func TestAdminDoctorUHRPLegacySkippedWhenOverlayOff(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token"})
	row := doctorResultByID(t, adminDoctorRows(t, srv), "overlay.uhrp_legacy")
	if row.Status != doctor.StatusSkipped || row.Code != doctor.CodeNotApplicable {
		t.Fatalf("row with the overlay off = %#v", row)
	}
}

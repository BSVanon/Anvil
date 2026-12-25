package api

import (
	"context"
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

// The count is the operator's: a scoped admin-read call gets the manifest's
// placeholder (skipped, no fields), never the live count.
func TestAdminDoctorUHRPLegacyCountIsOperatorOnly(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{UHRPLegacySubmits: func() int { return 3 }}})
	row := func(report doctor.Report) doctor.Result {
		for _, result := range report.Results {
			if result.ID == doctor.UHRPLegacyID {
				return result
			}
		}
		return doctor.Result{}
	}
	scoped, _ := srv.collectAdminDoctor(context.Background(), true)
	if got := row(scoped); got.Status == doctor.StatusOK || len(got.Fields) != 0 {
		t.Fatalf("a scoped call received the live row: %#v", got)
	}
	operator, _ := srv.collectAdminDoctor(context.Background(), false)
	if got := row(operator); got.Status != doctor.StatusOK || got.Fields["legacy_submits"] != 3 {
		t.Fatalf("the operator call lost the row or its count: %#v", got)
	}
}

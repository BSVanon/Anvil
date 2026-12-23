package api

import (
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// A fresh root observation with a failing root row does not hold a due
// self-restart: root's rows are box conditions a restart neither causes nor
// cures. A failing row the daemon reports itself still holds it.
func TestSelfRestartIgnoresFailingRootObservedRows(t *testing.T) {
	for _, id := range []string{"process.orphan", "config.file_secret"} {
		t.Run(id, func(t *testing.T) {
			f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
			scope, path, reader := rootObservationFixture(t)
			raw, err := doctor.EncodeRootObservation([]doctor.Result{{ID: id, Status: doctor.StatusFail}}, nil, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err := scope.WriteRootFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			f.srv.admin.cfg.RootObservation = reader
			if !rootRowFails(t, f, id) {
				t.Fatalf("the fixture does not report %s as failing", id)
			}
			f.at(utc(23, 3, 0))
			if !f.tick() {
				t.Fatalf("a failing %s held the restart", id)
			}
			f.awaitRestart()
		})
	}
	t.Run("a daemon row still holds it", func(t *testing.T) {
		f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
		scope, path, reader := rootObservationFixture(t)
		raw, err := doctor.EncodeRootObservation([]doctor.Result{{ID: "process.orphan", Status: doctor.StatusFail}}, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := scope.WriteRootFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		f.srv.admin.cfg.RootObservation = reader
		f.setLocal(doctor.Result{ID: "api.reachable", Status: doctor.StatusFail, Summary: "fixture"})
		f.at(utc(23, 3, 0))
		f.assertNoRestart("a row the daemon reports fails")
	})
}

func rootRowFails(t *testing.T, f *selfRestartFixture, id string) bool {
	t.Helper()
	report, _ := f.srv.collectAdminDoctor(t.Context(), false)
	for _, result := range report.Results {
		if result.ID == id {
			return result.Status == doctor.StatusFail
		}
	}
	return false
}

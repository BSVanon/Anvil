package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

var rootDoctorNow = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

// rootObservationFixture is a root scope owned by the test user with this
// node's observation path, and a reader the way the daemon wires it.
func rootObservationFixture(t *testing.T) (updatepolicy.RootScope, string, RootObservationReader) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	scope := updatepolicy.RootScope{Path: root, UID: os.Geteuid()}
	path := doctor.RootObservationPath(filepath.Join(root, "run", "anvil_doctor"), "/etc/anvil/node-a.toml")
	return scope, path, func(now time.Time) ([]doctor.Result, []doctor.Result) {
		return doctor.ReadRootObservation(scope, path, now, nil)
	}
}

func rootDoctorServer(reader RootObservationReader) *Server {
	return NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		Doctor:          doctor.Inputs{Configured: true, ConfigLoaded: true, Now: func() time.Time { return rootDoctorNow }},
		RootObservation: reader,
	}})
}

func writeRootRows(t *testing.T, scope updatepolicy.RootScope, path string, generated time.Time) {
	t.Helper()
	raw, err := doctor.EncodeRootObservation([]doctor.Result{
		{ID: "process.orphan", Status: doctor.StatusFail},
		{ID: "systemd.service_active", Status: doctor.StatusOK, Fields: map[string]any{"unit": "anvil-a.service"}},
	}, nil, generated)
	if err != nil {
		t.Fatal(err)
	}
	if err := scope.WriteRootFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A node with no observation file answers byte for byte as a node without the
// reader, which is how every node answered before.
func TestAdminDoctorWithoutAnObservationFileIsUnchanged(t *testing.T) {
	_, _, reader := rootObservationFixture(t)
	before := tokenAdminRequest(rootDoctorServer(nil), http.MethodGet, "/admin/doctor", "token", "")
	after := tokenAdminRequest(rootDoctorServer(reader), http.MethodGet, "/admin/doctor", "token", "")
	if before.Code != http.StatusOK || after.Code != http.StatusOK {
		t.Fatalf("status %d %d", before.Code, after.Code)
	}
	if before.Body.String() != after.Body.String() {
		t.Fatalf("answers differ:\n%s\n%s", before.Body.String(), after.Body.String())
	}
	for _, result := range adminDoctorRows(t, rootDoctorServer(reader)) {
		if result.ID == doctor.RootObservationID {
			t.Fatal("the freshness row appears without a file")
		}
	}
}

func TestAdminDoctorReportsAFreshRootObservation(t *testing.T) {
	scope, path, reader := rootObservationFixture(t)
	writeRootRows(t, scope, path, rootDoctorNow.Add(-5*time.Minute))
	rows := adminDoctorRows(t, rootDoctorServer(reader))
	assertDoctorStatus(t, rows, "process.orphan", doctor.StatusFail)
	assertDoctorStatus(t, rows, "systemd.service_active", doctor.StatusOK)
	assertDoctorStatus(t, rows, "systemd.crash_loop", doctor.StatusRootOnly)
	assertDoctorStatus(t, rows, "automatic_update.remediation", doctor.StatusRootOnly)
	fresh := doctorResultByID(t, rows, doctor.RootObservationID)
	if fresh.Status != doctor.StatusOK || fresh.Fields["age_seconds"] != float64(300) {
		t.Fatalf("freshness row = %+v", fresh)
	}
}

func TestAdminDoctorFallsBackToRootOnlyForAStaleOrUntrustedFile(t *testing.T) {
	scope, path, reader := rootObservationFixture(t)
	writeRootRows(t, scope, path, rootDoctorNow.Add(-46*time.Minute))
	rows := adminDoctorRows(t, rootDoctorServer(reader))
	assertDoctorStatus(t, rows, "process.orphan", doctor.StatusRootOnly)
	if row := doctorResultByID(t, rows, doctor.RootObservationID); row.Status != doctor.StatusWarn || row.Fields["reason"] != doctor.RootObservationStaleReason {
		t.Fatalf("stale row = %+v", row)
	}
	writeRootRows(t, scope, path, rootDoctorNow)
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	rows = adminDoctorRows(t, rootDoctorServer(reader))
	assertDoctorStatus(t, rows, "process.orphan", doctor.StatusRootOnly)
	if row := doctorResultByID(t, rows, doctor.RootObservationID); row.Status != doctor.StatusWarn || row.Fields["reason"] != doctor.RootObservationUntrustedReason {
		t.Fatalf("untrusted row = %+v", row)
	}
}

// The rows stay operator-only: no token is refused, a scoped call sees the
// collection as before, and the public status answer does not change.
func TestRootObservationStaysOperatorOnly(t *testing.T) {
	scope, path, reader := rootObservationFixture(t)
	writeRootRows(t, scope, path, rootDoctorNow)
	srv := rootDoctorServer(reader)
	if recorder := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "", ""); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("no token: status %d", recorder.Code)
	}
	if recorder := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "wrong", ""); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: status %d", recorder.Code)
	}
	scoped, _ := srv.collectAdminDoctor(context.Background(), true)
	plain, _ := rootDoctorServer(nil).collectAdminDoctor(context.Background(), true)
	assertDoctorStatus(t, scoped.Results, "process.orphan", doctor.StatusRootOnly)
	if len(scoped.Results) != len(plain.Results) {
		t.Fatalf("scoped rows %d, want %d", len(scoped.Results), len(plain.Results))
	}
	// Public routes: the same top-level answer with and without a file, and
	// nothing from the observation in it.
	public := func(reader RootObservationReader) map[string]bool {
		server := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.Admin.RootObservation = reader })
		recorder := httptest.NewRecorder()
		server.mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/status", nil))
		body := recorder.Body.String()
		for _, leak := range []string{"root_observation", "anvil_doctor", "process.orphan", "systemd."} {
			if strings.Contains(body, leak) {
				t.Fatalf("/status carries %q: %s", leak, body)
			}
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(recorder.Body.Bytes(), &fields); err != nil {
			t.Fatalf("/status %d: %v", recorder.Code, err)
		}
		keys := make(map[string]bool, len(fields))
		for key := range fields {
			keys[key] = true
		}
		return keys
	}
	if with, without := public(reader), public(nil); !reflect.DeepEqual(with, without) {
		t.Fatalf("public status fields changed: %v vs %v", with, without)
	}
}

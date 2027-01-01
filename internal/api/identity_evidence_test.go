package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	ldbStorage "github.com/syndtr/goleveldb/leveldb/storage"
)

func TestAdminDoctorIdentityEvidenceOperatorOnly(t *testing.T) {
	inputs := doctor.Inputs{Configured: true, IdentityEvidence: func() health.IdentityEvidenceStatus {
		return health.IdentityEvidenceStatus{
			State: health.IdentityEvidenceComplete, CountsReadable: true, RIDMismatch: 37, Pending: 12, StrayRVO: 4,
			IdentitySweepCounts: health.IdentitySweepCounts{Examined: 300, Removed: 11, Transient: 1},
			CleanupIDsCleaned:   3, CleanupSiblingsWithheld: 135, CleanupTransient: 2, CleanupMissingRevocation: 1,
		}
	}}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Doctor: inputs}})
	t.Cleanup(srv.Close)
	fixture := newScopedFixture(t, srv, 0)
	caller := fixture.add(t, "scoped-reader", []string{sidecar.ScopeAdminRead}, nil)
	row := func(body string) doctor.Result {
		t.Helper()
		var report doctor.Report
		require.NoError(t, json.Unmarshal([]byte(body), &report))
		return doctorResultByID(t, report.Results, doctor.IdentityEvidenceID)
	}

	anonymous := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "", "")
	require.Equal(t, http.StatusUnauthorized, anonymous.Code)
	operator := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	require.Equal(t, http.StatusOK, operator.Code)
	operatorRow := row(operator.Body.String())
	require.EqualValues(t, 37, operatorRow.Fields["identity_rid_mismatch"])
	require.EqualValues(t, 12, operatorRow.Fields["pending"])
	for key, count := range map[string]int{
		"sweep_examined": 300, "sweep_removed": 11, "sweep_transient": 1,
		"cleanup_ids_cleaned": 3, "cleanup_siblings_withheld": 135,
		"cleanup_transient": 2, "cleanup_missing_revocation": 1, "stray_rvo": 4,
	} {
		require.EqualValues(t, count, operatorRow.Fields[key], key)
	}

	scoped := fixture.call(t, caller, http.MethodGet, "/admin/doctor", nil)
	require.Equal(t, http.StatusOK, scoped.status)
	got := row(scoped.body)
	require.Empty(t, got.Fields)
	placeholder := doctor.Collect(t.Context(), doctor.Inputs{Configured: true})
	want := doctorResultByID(t, placeholder.Results, doctor.IdentityEvidenceID)
	require.Equal(t, want, got)
}

func TestStatusIdentityEvidenceReadsOnlyLatch(t *testing.T) {
	db, err := leveldb.Open(ldbStorage.NewMemStorage(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	lookup, err := lookups.NewIdentityLookupService(storage.NewForBoot(db), db)
	require.NoError(t, err)
	var uvReads, pendingReads int
	fullStatus := func() health.IdentityEvidenceStatus {
		status := lookup.IdentityEvidenceStatus()
		uvReads += status.Unresolved
		pendingReads += status.Pending
		return status
	}
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Admin.Doctor.IdentityEvidence = fullStatus
		cfg.Admin.IdentityEvidenceState = lookup.IdentityEvidenceState
	})
	t.Cleanup(srv.Close)
	check := func(t *testing.T, state string) {
		t.Helper()
		batch := new(leveldb.Batch)
		for i := range 500 {
			batch.Put(fmt.Appendf(nil, "lk_identity:v2:uv:%064x:0", i), []byte(`{"boots":1}`))
		}
		pending := fmt.Appendf(nil, "lk_identity:v2:rpend:%064x:0", 500)
		batch.Put(pending, nil)
		require.NoError(t, db.Write(batch, nil))
		t.Cleanup(func() { require.NoError(t, db.Delete(pending, nil)) })
		counts := lookup.IdentityEvidenceStatus()
		require.True(t, counts.CountsReadable)
		require.Equal(t, 500, counts.Unresolved)
		require.Equal(t, 1, counts.Pending)
		uvReads, pendingReads = 0, 0

		response := tokenAdminRequest(srv, http.MethodGet, "/status", "", "")
		require.Equal(t, http.StatusOK, response.Code)
		var body struct {
			OverlayHealth struct {
				IdentityEvidence map[string]string `json:"identity_evidence"`
			} `json:"overlay_health"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
		require.Equal(t, map[string]string{"state": state}, body.OverlayHealth.IdentityEvidence)
		require.Equal(t, [2]int{}, [2]int{uvReads, pendingReads}, "status read unresolved and pending evidence rows")
	}
	t.Run("closed", func(t *testing.T) { check(t, health.IdentityEvidenceClosed) })
	require.NoError(t, lookup.RunIdentityEvidencePass(t.Context()))
	t.Run("complete", func(t *testing.T) { check(t, health.IdentityEvidenceComplete) })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, lookup.RunIdentityEvidencePass(ctx), context.Canceled)
	t.Run("failed", func(t *testing.T) { check(t, health.IdentityEvidenceFailed) })
}

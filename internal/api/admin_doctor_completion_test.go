package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

const completionTestTopic = "tm_neutral"
const completionTestID = "overlay.index_completion_pending"

func completionDoctorServer(store *storage.Storage) *Server {
	return NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		TopicBoot:   operations.State{Loaded: []operations.Entry{{Manager: completionTestTopic}}},
		TopicHealth: health.New(), TopicCompletion: store,
	}})
}

func completionDoctorRows(t *testing.T, srv *Server) []doctor.Result {
	t.Helper()
	rec := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	require.Equal(t, http.StatusOK, rec.Code)
	var response struct{ Results []doctor.Result }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	return response.Results
}

func TestAdminDoctorBracketsCompletionThroughLaterProbe(t *testing.T) {
	for _, test := range []struct {
		name  string
		clear bool
		count float64
	}{
		{"write remains owed", false, 1},
		{"write clears during request", true, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			store := storage.New(db)
			srv := completionDoctorServer(store)
			before := completionDoctorRows(t, srv)
			require.Equal(t, doctor.StatusOK, doctorResultByID(t, before, "overlay.declared_reindex").Status)
			tx := &overlay.AppliedTransaction{Topic: completionTestTopic, Txid: &chainhash.Hash{1}}
			srv.RegisterHealthCheck("late_probe", func() string {
				require.NoError(t, store.InsertOutputs(t.Context(), tx.Topic, tx.Txid, nil, nil, nil, nil))
				if test.clear {
					require.NoError(t, store.InsertAppliedTransaction(t.Context(), tx))
				}
				return ""
			})
			rows := completionDoctorRows(t, srv)
			for _, row := range rows {
				if row.ID == "overlay.declared_reindex" {
					require.NotEqual(t, doctor.StatusOK, row.Status)
				}
			}
			pending := doctorResultByID(t, rows, completionTestID)
			require.Equal(t, doctor.StatusWarn, pending.Status)
			require.Equal(t, "overlay", pending.Section)
			require.Equal(t, test.count, pending.Fields["count"])
		})
	}
}

func TestCompletionScanFailureWarnsInStatusAndDoctor(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	require.NoError(t, err)
	require.NoError(t, db.Close()) // The owed-prefix iterator now fails before its first key.
	store := storage.New(db)
	require.False(t, store.BeginCompletionClaim()())
	require.False(t, store.BeginCompletionClaim(completionTestTopic)())
	srv := completionDoctorServer(store)
	const warning = "index completion state could not be read"
	t.Run("doctor", func(t *testing.T) {
		rows := completionDoctorRows(t, srv)
		pending := doctorResultByID(t, rows, completionTestID)
		require.Equal(t, warning, pending.Summary)
		require.Equal(t, "overlay", pending.Section)
		for _, row := range rows {
			if row.ID == "overlay.declared_reindex" {
				require.NotEqual(t, doctor.StatusOK, row.Status)
			}
		}
	})
	t.Run("status", func(t *testing.T) {
		head, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, head.Close()) })
		srv.headerStore = head
		status := httptest.NewRecorder()
		srv.Mux().ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/status", nil))
		require.Equal(t, http.StatusOK, status.Code)
		require.Contains(t, status.Body.String(), warning)
	})
}

func TestAdminCompletionAbandonmentCountUnavailable(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	store := storage.New(db)
	require.NoError(t, db.Put([]byte("oab:active"), []byte{0xff}, nil))
	srv := completionDoctorServer(store)
	t.Cleanup(srv.Close)
	srv.admin.cfg.TopicBoot.Loaded[0].ReindexSuggested = true
	t.Run("doctor", func(t *testing.T) {
		row := doctorResultByID(t, completionDoctorRows(t, srv), "overlay.declared_reindex")
		require.Equal(t, doctor.StatusWarn, row.Status)
		require.Equal(t, "abandonment count unavailable", row.Summary)
		require.Empty(t, row.Fields)
	})
	t.Run("topics", func(t *testing.T) {
		srv.admin.cfg.TopicDir = t.TempDir()
		rec := tokenAdminRequest(srv, http.MethodGet, "/admin/topics", "token", "")
		require.Equal(t, http.StatusOK, rec.Code)
		var response adminTopicsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		require.Len(t, response.Active, 1)
		require.True(t, response.Active[0].ReindexSuggested)
	})
}

func TestAdminDoctorReportsUnreadableAbandonments(t *testing.T) {
	for _, mode := range []string{"initialization", "read"} {
		t.Run(mode, func(t *testing.T) {
			db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
			require.NoError(t, err)
			if mode == "initialization" {
				require.NoError(t, db.Close())
			} else {
				t.Cleanup(func() { require.NoError(t, db.Close()) })
			}
			store := storage.New(db)
			if mode == "read" {
				require.NoError(t, db.Put([]byte("oab:active"), []byte{0xff}, nil))
			}
			srv := completionDoctorServer(store)
			t.Cleanup(srv.Close)
			row := doctorResultByID(t, completionDoctorRows(t, srv), doctor.IndexCompletionAbandonedID)
			require.Equal(t, doctor.StatusWarn, row.Status)
			require.EqualValues(t, "index_completion_abandonment_unreadable", row.Code)
			require.Empty(t, row.Fields)
		})
	}
}

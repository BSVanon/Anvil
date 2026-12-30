package api

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func TestAdminDoctorOverlayCompletionOperatorOnly(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "overlay"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	id := chainhash.Hash{1}
	require.NoError(t, db.Put([]byte("owe:"+completionTestTopic+":"+id.String()), []byte{0xff}, nil))
	// Recount the deliberately unreadable fixture entry before dropping it.
	store := storage.New(db)
	added, err := store.DropUndecodableOwed(storage.OwedPair{Topic: completionTestTopic, Txid: id}, nil)
	require.NoError(t, err)
	require.True(t, added)
	srv := completionDoctorServer(store)
	srv.admin.cfg.TopicDir = t.TempDir()
	t.Cleanup(srv.Close)
	headerStore, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, headerStore.Close()) })
	srv.headerStore = headerStore
	calls := 0
	srv.admin.cfg.RepairOverlayCompletion = func(context.Context) error {
		calls++
		entries, err := store.Abandonments()
		if err != nil {
			return err
		}
		return store.ResolveAbandonment(entries[0])
	}
	const path = "/admin/doctor/overlay-completion"
	scoped := newScopedFixture(t, srv, 0)
	caller := scoped.add(t, "scoped", []string{sidecar.ScopeAdminRead, sidecar.ScopeAdminWrite}, nil)
	key, issuer, _ := newKeyWallet(t)
	const appTopic = "fixture:content"
	appStore := testServer(t).envelopeStore
	seedEnvelope(t, appStore, appTopic, &envelope.Monetization{Model: envelope.MonetizationToken, AuthPubkey: issuer})
	gate := NewTokenGate(NewTopicMonetizationResolver(appStore), true)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for _, token := range []string{"", "wrong"} {
			response := tokenAdminRequest(srv, method, path, token, "")
			require.Equal(t, http.StatusUnauthorized, response.Code)
			require.NotContains(t, response.Body.String(), id.String())
			require.JSONEq(t, `{"error":"authentication required"}`, response.Body.String())
		}
		app := httptest.NewRequest(http.MethodGet, "/data?topic="+appTopic, nil)
		app.Header.Set("X-App-Token", mintAppToken(key, appTopic))
		denied := httptest.NewRecorder()
		validated := false
		gate.Middleware(func(w http.ResponseWriter, authenticated *http.Request) {
			validated = appTokenTopicMatches(authenticated, appTopic)
			adminRequest := httptest.NewRequest(method, path, nil).WithContext(authenticated.Context())
			adminRequest.Header = authenticated.Header.Clone()
			srv.Handler().ServeHTTP(w, adminRequest)
		}).ServeHTTP(denied, app)
		require.True(t, validated, "the app credential must pass the topic token gate")
		require.Equal(t, http.StatusUnauthorized, denied.Code)
		require.JSONEq(t, `{"error":"authentication required"}`, denied.Body.String())

		scopedReply := scoped.call(t, caller, method, path, nil)
		requireScopedDenial(t, scopedReply)
		require.NotContains(t, scopedReply.body, id.String())
	}
	// An unreadable list row must not suppress warnings or suggestions.
	rowKey := binary.BigEndian.AppendUint64([]byte("oab:list:"), 1)
	row, err := db.Get(rowKey, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put(rowKey, []byte{0xff}, nil))
	for _, request := range []struct{ path, token string }{{"/status", ""}, {"/admin/doctor", "token"}} {
		response := tokenAdminRequest(srv, http.MethodGet, request.path, request.token, "")
		require.Equal(t, http.StatusOK, response.Code)
		require.NotContains(t, response.Body.String(), id.String())
		require.Contains(t, response.Body.String(), "index completion work was abandoned")
	}
	topics := tokenAdminRequest(srv, http.MethodGet, "/admin/topics", "token", "")
	require.Equal(t, http.StatusOK, topics.Code)
	require.Contains(t, topics.Body.String(), `"reindex_suggested":true`)
	require.NoError(t, db.Put(rowKey, row, nil))
	operator := httptest.NewRequest(http.MethodGet, path, nil)
	operator.Header.Set("Authorization", "Bearer token")
	list := httptest.NewRecorder()
	srv.Handler().ServeHTTP(list, operator)
	require.Equal(t, http.StatusOK, list.Code)
	require.Contains(t, list.Body.String(), id.String())
	require.Zero(t, calls)
	result := tokenAdminRequest(srv, http.MethodPost, path, "token", "")
	require.Equal(t, http.StatusNoContent, result.Code)
	require.Empty(t, result.Body.String())
	require.Equal(t, 1, calls)
	list = tokenAdminRequest(srv, http.MethodGet, path, "token", "")
	require.Equal(t, http.StatusOK, list.Code)
	require.JSONEq(t, `{"abandoned":[]}`, list.Body.String())
}

func TestStatusAbandonmentBackfillAtBoot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "overlay")
	db, err := leveldb.OpenFile(dir, nil)
	require.NoError(t, err)
	id := chainhash.Hash{0x24}
	goodID := chainhash.Hash{0x25}
	badKey := binary.BigEndian.AppendUint64([]byte("oab:list:"), 1)
	require.NoError(t, db.Put(badKey, []byte("unreadable fixture "+id.String()), nil))
	goodEntry, err := json.Marshal(&storage.Abandonment{
		OwedPair: storage.OwedPair{Topic: completionTestTopic, Txid: goodID}, ErrorClass: "fixture",
	})
	require.NoError(t, err)
	require.NoError(t, db.Put(binary.BigEndian.AppendUint64([]byte("oab:list:"), 2), goodEntry, nil))
	require.NoError(t, db.Put([]byte("oab:sequence"), binary.BigEndian.AppendUint64(nil, 2), nil))
	require.NoError(t, db.Put([]byte("oab:topic:"+completionTestTopic), binary.BigEndian.AppendUint64(nil, 1), nil))
	require.NoError(t, db.Close())

	var logs lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	headerStore, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, headerStore.Close()) })
	status := func(store *storage.Storage) string {
		t.Helper()
		srv := completionDoctorServer(store)
		defer srv.Close()
		srv.headerStore = headerStore
		reply := tokenAdminRequest(srv, http.MethodGet, "/status", "", "")
		require.Equal(t, http.StatusOK, reply.Code)
		require.NotContains(t, reply.Body.String(), id.String())
		require.NotContains(t, reply.Body.String(), goodID.String())
		return reply.Body.String()
	}

	t.Run("backfill-write-fails", func(t *testing.T) {
		db, err := leveldb.OpenFile(dir, &opt.Options{ReadOnly: true})
		require.NoError(t, err)
		defer db.Close()
		store := storage.New(db)
		for range 2 {
			reply := status(store)
			require.Contains(t, reply, "abandonment count unavailable")
			require.NotContains(t, reply, `"index_completion_abandoned"`)
		}
		captured := string(logs.Bytes())
		require.Equal(t, 1, strings.Count(captured, "overlay abandonment count backfill failed"))
		require.Contains(t, captured, "error_class=")
		require.NotContains(t, captured, id.String())
	})
	t.Run("corrupt-row-skipped", func(t *testing.T) {
		db, err := leveldb.OpenFile(dir, nil)
		require.NoError(t, err)
		defer db.Close()
		store := storage.New(db)
		lifetime, err := store.AbandonmentCount()
		require.NoError(t, err)
		require.Equal(t, 2, lifetime)
		require.Contains(t, status(store), "index completion work was abandoned (1)")
		captured := string(logs.Bytes())
		require.Contains(t, captured, "error_class=invalid_abandonment count=1")
		require.NotContains(t, captured, id.String())
		skipped, err := db.Get([]byte("oab:skipped"), nil)
		require.NoError(t, err)
		require.Equal(t, binary.BigEndian.AppendUint64(nil, 1), skipped)
		entries, err := store.Abandonments()
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, goodID, entries[0].Txid)
		require.NotEqual(t, storage.AbandonmentBookkeepingReset, entries[0].ErrorClass)
		require.NoError(t, db.Put([]byte("owe:"+completionTestTopic+":"+id.String()), []byte{0xff}, nil))
		added, err := store.DropUndecodableOwed(storage.OwedPair{Topic: completionTestTopic, Txid: id}, nil)
		require.NoError(t, err)
		require.True(t, added)
		reply := status(store)
		require.Contains(t, reply, "index completion work was abandoned (2)")
		require.NotContains(t, reply, "abandonment count unavailable")
		entries, err = store.Abandonments()
		require.NoError(t, err)
		require.Len(t, entries, 2)
		require.Equal(t, goodID, entries[0].Txid)
		require.NoError(t, store.ResolveAbandonment(entries[0]))
		require.NoError(t, store.ResolveAbandonment(entries[1]))
		require.NotContains(t, status(store), "index completion work was abandoned")
	})
}

package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestIdentityEvidenceBootRollback(t *testing.T) {
	dir := t.TempDir()
	n := newFaultNode(t, dir, nil, true)
	n.close()

	f := newIdentityTFixture(t)
	tx := f.tx(t, 71, true)
	point := identityTPoint(tx, 0)
	suffix := point.Txid.String() + ":0"
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx, score: int64(submitT3103Score)})
	db := openIdentityEvidenceBootDB(t, dir)
	// v3.10.3 storage.markSpent keeps the primary and drops its live scores.
	key := []byte("ovl3:" + identityTTopic + ":" + suffix)
	body, err := db.Get(key, nil)
	require.NoError(t, err)
	var record map[string]any
	require.NoError(t, json.Unmarshal(body, &record))
	spend := f.tx(t, 72, true)
	record["spent"], record["spendingTxid"] = true, spend.TxID().String()
	body, err = json.Marshal(record)
	require.NoError(t, err)
	batch := new(leveldb.Batch)
	batch.Put(key, body)
	score := fmt.Sprintf("%s:%016x:%s", identityTTopic, math.Float64bits(submitT3103Score), suffix)
	batch.Delete([]byte("topi3:" + score))
	batch.Delete([]byte("pub3:" + score))
	require.NoError(t, db.Write(batch, nil))
	require.NoError(t, db.Close())

	checked := false
	n.beforeOverlay = func(rt *nodeRuntime) {
		rt.runIdentityEvidencePass = func(s *lookups.IdentityLookupService) error {
			require.False(t, s.IdentityEvidenceReady())
			require.Equal(t, health.IdentityEvidenceClosed, s.IdentityEvidenceStatus().State)
			err := s.RunIdentityEvidencePass(t.Context())
			require.NoError(t, err)
			require.True(t, s.IdentityEvidenceReady())
			assertIdentityBootEvidence(t, rt.overlayDir.DB(), tx, true)
			checked = true
			return nil
		}
	}
	n.boot()
	assertIdentityBootEvidence(t, n.rt.overlayDir.DB(), tx, true)
	require.True(t, checked)
}

func TestIdentityEvidenceBootMigratesFirst(t *testing.T) {
	dir := t.TempDir()
	f := newIdentityTFixture(t)
	live, spent := f.tx(t, 73, true), f.tx(t, 74, true)
	db := openIdentityEvidenceBootDB(t, dir)
	for _, tx := range []*transaction.Transaction{live, spent} {
		id := tx.TxID().String()
		body, err := json.Marshal(map[string]any{"topic": identityTTopic, "txid": id, "vout": 0, "spent": tx == spent})
		require.NoError(t, err)
		require.NoError(t, db.Put([]byte("ovl:"+identityTTopic+":"+id+":0"), body, nil))
		putIdentityBootBEEF(t, db, tx)
	}
	require.NoError(t, db.Close())

	checked := false
	n := &faultNode{t: t, dir: dir, beforeOverlay: func(rt *nodeRuntime) {
		rt.runIdentityEvidencePass = func(s *lookups.IdentityLookupService) error {
			for _, tx := range []*transaction.Transaction{live, spent} {
				has, err := rt.overlayDir.DB().Has([]byte("ovl3:"+identityTTopic+":"+tx.TxID().String()+":0"), nil)
				require.NoError(t, err)
				require.True(t, has, "Migrate must have imported the primary")
			}
			require.False(t, s.IdentityEvidenceReady())
			require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
			require.True(t, s.IdentityEvidenceReady())
			assertIdentityBootEvidence(t, rt.overlayDir.DB(), live, false)
			assertIdentityBootEvidence(t, rt.overlayDir.DB(), spent, true)
			checked = true
			return nil
		}
	}}
	n.start()
	require.True(t, checked, "daemon did not reconcile the migrated primaries")
	require.True(t, n.rt.identityLookup != nil && n.rt.identityLookup.IdentityEvidenceReady())
	require.Equal(t, 2, n.rt.identityLookup.IdentityEvidenceStatus().Promoted)
}

func openIdentityEvidenceBootDB(t *testing.T, dir string) *leveldb.DB {
	t.Helper()
	db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
	require.NoError(t, err)
	return db
}

func putIdentityBootBEEF(t *testing.T, db *leveldb.DB, tx *transaction.Transaction) {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	body, err := storage.StorableBEEFBytes(beef, tx.TxID())
	require.NoError(t, err)
	require.NoError(t, db.Put([]byte("beef3:"+tx.TxID().String()), body, nil))
}

func assertIdentityBootEvidence(t *testing.T, db *leveldb.DB, tx *transaction.Transaction, spent bool) {
	t.Helper()
	id := identityBootRevelationID(t, tx)
	suffix := tx.TxID().String() + ":0"
	rid, err := db.Get([]byte("lk_identity:v2:rid:"+suffix), nil)
	require.NoError(t, err)
	require.Equal(t, id, string(rid))
	for key, want := range map[string]bool{"rvo:" + id + ":" + suffix: true, "rgone:" + id: spent} {
		has, err := db.Has([]byte("lk_identity:v2:"+key), nil)
		require.NoError(t, err)
		require.Equal(t, want, has, key)
	}
}

func identityBootRevelationID(t *testing.T, tx *transaction.Transaction) string {
	t.Helper()
	cert, err := topics.ParseIdentityLockingScript(*tx.Outputs[0].LockingScript)
	require.NoError(t, err)
	id, err := topics.IdentityRevelationID(cert)
	require.NoError(t, err)
	return hex.EncodeToString(id[:])
}

func TestIdentityEvidenceBootStartupOrder(t *testing.T) {
	rt := identityEvidenceRuntime(t, t.TempDir())
	entered, release, returned, booted := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	releasePass := sync.OnceFunc(func() { close(release) })
	started := make(chan string, 2)
	rt.startMesh = func() { started <- "mesh" }
	rt.startGASP = func(gaspDiscoveryPolicy) { started <- "GASP" }
	rt.runIdentityEvidencePass = func(s *lookups.IdentityLookupService) error {
		close(entered)
		<-release
		// A pass error must still permit startup.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := s.RunIdentityEvidencePass(ctx)
		close(returned)
		return err
	}
	go func() {
		defer close(booted)
		rt.wireServices()
	}()
	defer func() {
		releasePass()
		<-booted
		rt.close()
	}()
	select {
	case <-entered:
	case <-booted:
		t.Fatal("daemon started without invoking the evidence pass")
	case <-time.After(5 * time.Second):
		t.Fatal("startup did not reach the evidence pass")
	}
	select {
	case early := <-started:
		t.Fatalf("%s started before the pass returned", early)
	case <-booted:
		t.Fatal("daemon startup returned while the pass was held")
	case <-time.After(50 * time.Millisecond):
	}
	rt.httpServersMu.Lock()
	listeners := len(rt.httpServers)
	rt.httpServersMu.Unlock()
	require.Zero(t, listeners)
	conn, err := net.DialTimeout("tcp", rt.cfg.Node.APIListen, time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatal("HTTP and inbound GASP became reachable before the pass returned")
	}
	select {
	case <-returned:
		t.Fatal("pass returned before release")
	default:
	}
	// Release explicitly so the same startup can prove it serves the failed status.
	releasePass()
	<-booted
	require.Len(t, started, 2)
	require.Equal(t, "mesh", <-started)
	require.Equal(t, "GASP", <-started)
	require.False(t, rt.identityLookup.IdentityEvidenceReady())
	assertIdentityEvidenceBootReports(t, rt, health.IdentityEvidenceFailed)
	r := httptest.NewRequest(http.MethodPost, "/requestSyncResponse", strings.NewReader("{"))
	w := httptest.NewRecorder()
	rt.srv.Handler().ServeHTTP(w, r)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func identityEvidenceRuntime(t *testing.T, dir string) *nodeRuntime {
	t.Helper()
	cfg := &config.Config{}
	cfg.Node.DataDir, cfg.Node.APIListen = dir, freeLoopbackAddress(t)
	cfg.Overlay.Enabled = true
	cfg.API.AuthToken = faultOperatorToken
	cfg.Providers.Order = []string{txsource.WhatsOnChain}
	cfg.Providers.WhatsOnChainURL = "http://127.0.0.1:1"
	hs, err := headers.NewTestStore(filepath.Join(cfg.Node.DataDir, "headers"))
	require.NoError(t, err)
	rt := &nodeRuntime{cfg: cfg, logger: faultDebugLogger(&faultLogBuffer{}), headerStore: hs}
	rt.syncer = headers.NewSyncer(hs, wire.MainNet, rt.logger)
	rt.addCleanup(func() { _ = hs.Close() })
	rt.wireStores()
	t.Cleanup(func() { health.Default.SetDeclaredQuotaSource(nil) })
	return rt
}

func assertIdentityEvidenceBootReports(t *testing.T, rt *nodeRuntime, state string) {
	t.Helper()
	for route, want := range map[string]string{
		"/status":       `"identity_evidence":{`,
		"/admin/doctor": `"id":"overlay.identity_evidence"`,
	} {
		r := httptest.NewRequest(http.MethodGet, route, nil)
		if route == "/admin/doctor" {
			r.Header.Set("Authorization", "Bearer "+faultOperatorToken)
		}
		w := httptest.NewRecorder()
		rt.srv.Handler().ServeHTTP(w, r)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), want)
		require.Contains(t, w.Body.String(), `"state":"`+state+`"`)
		if route == "/status" {
			// The public route carries the latch state only; counts stay on operator surfaces.
			require.Contains(t, w.Body.String(), `"identity_evidence":{"state":"`+state+`"}`)
			require.NotContains(t, w.Body.String(), `"identity_rid_mismatch":`)
			require.NotContains(t, w.Body.String(), `"permanently_unresolved":`)
			require.NotContains(t, w.Body.String(), `"sweep_examined":`)
			require.NotContains(t, w.Body.String(), `"cleanup_ids_cleaned":`)
		}
		if route == "/admin/doctor" {
			require.Contains(t, w.Body.String(), `"identity_rid_mismatch":`)
			var response map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			original := doctorReportAdminGet
			doctorReportAdminGet = func(string, string) map[string]any { return response }
			t.Cleanup(func() { doctorReportAdminGet = original })
			results := doctorReportRegisteredHealth(rt.cfg, doctor.Inputs{})
			var observed bool
			for _, result := range results {
				if result.ID == doctor.IdentityEvidenceID {
					require.Equal(t, state, result.Fields["state"])
					observed = true
				}
			}
			require.True(t, observed, "CLI report omitted the live pass result")
		}
	}
}

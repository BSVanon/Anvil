package main

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const bootIdentityMarker = "lk_identity:converted"

func bootIdentitySuffix(point transaction.Outpoint) string {
	return fmt.Sprintf("%s:%d", point.Txid.String(), point.Index)
}

func bootIdentityRecord(t *testing.T, db *leveldb.DB, point transaction.Outpoint) int64 {
	t.Helper()
	raw, err := db.Get(identityTLegacyItemKey(point), nil)
	require.NoError(t, err)
	var item struct {
		V, Rules int
		At       int64 `json:"admitted_at"`
		Fields   map[string]string
	}
	require.NoError(t, json.Unmarshal(raw, &item))
	require.Equal(t, 2, item.V)
	require.Equal(t, 1, item.Rules)
	require.NotEmpty(t, item.Fields["handle"])
	return item.At
}

func bootIdentityRows(t *testing.T, db *leveldb.DB) map[string]string {
	t.Helper()
	rows := make(map[string]string)
	iter := db.NewIterator(util.BytesPrefix([]byte("lk_identity:")), nil)
	defer iter.Release()
	for iter.Next() {
		rows[string(iter.Key())] = string(iter.Value())
	}
	require.NoError(t, iter.Error())
	return rows
}

func TestIdentityConversionBootRepair(t *testing.T) {
	f := newIdentityTFixture(t)
	dir := t.TempDir()
	good, tie, bad := f.tx(t, 76, true), f.tx(t, 77, true), f.tx(t, 78, false)
	missing, malformed, reverse := f.tx(t, 79, true), f.tx(t, 80, true), f.tx(t, 81, true)
	spent, absent, rollback := f.tx(t, 82, true), f.tx(t, 83, true), f.tx(t, 84, true)
	identityTLegacyDB(t, dir, f,
		identityTLegacyRow{tx: good, at: 40}, identityTLegacyRow{tx: tie, at: 40},
		identityTLegacyRow{tx: bad}, identityTLegacyRow{tx: missing, noItem: true},
		identityTLegacyRow{tx: malformed, corruptItem: true}, identityTLegacyRow{tx: reverse, corruptItem: true},
		identityTLegacyRow{tx: spent, at: 30}, identityTLegacyRow{tx: absent, at: 30})
	db := openIdentityEvidenceBootDB(t, dir)
	point := func(tx *transaction.Transaction) transaction.Outpoint { return identityTPoint(tx, 0) }
	spentPoint := point(spent)
	require.NoError(t, storage.New(db).MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{&spentPoint}, identityTTopic, &chainhash.Hash{9}))
	require.NoError(t, db.Delete([]byte("ovl3:"+identityTTopic+":"+bootIdentitySuffix(point(absent))), nil))
	require.NoError(t, db.Put([]byte("lk_identity:v2:rev:"+bootIdentitySuffix(point(reverse))),
		fmt.Appendf(nil, `{"gen":1,"keys":[%q]}`, identityTLegacyItemKey(point(reverse))), nil))
	require.NoError(t, db.Close())

	n := newFaultNode(t, dir, nil, true)
	db = n.rt.overlayDir.DB()
	rows := bootIdentityRows(t, db)
	require.Contains(t, rows, bootIdentityMarker)
	require.EqualValues(t, 40, bootIdentityRecord(t, db, point(good)))
	require.EqualValues(t, 40, bootIdentityRecord(t, db, point(tie)))
	require.GreaterOrEqual(t, binary.BigEndian.Uint64([]byte(rows["lk_identity:clock"])), uint64(40))
	for _, tx := range []*transaction.Transaction{missing, malformed, reverse} {
		require.Greater(t, bootIdentityRecord(t, db, point(tx)), int64(40))
	}
	require.JSONEq(t, `{"code":"not_identity"}`, rows["lk_identity:v2:wth:"+bootIdentitySuffix(point(bad))])
	require.NotContains(t, rows, string(identityTLegacyItemKey(point(spent))))
	require.NotContains(t, rows, string(identityTLegacyItemKey(point(absent))))
	require.Contains(t, rows, "lk_identity:gone:"+bootIdentitySuffix(point(spent)))
	require.NotContains(t, rows, "lk_identity:gone:"+bootIdentitySuffix(point(absent)))

	found := n.view([]faultQuery{f.bySubject(t), identityTQuery(t, map[string]any{
		"certifierKey": hex.EncodeToString(f.certifierKey.Compressed()),
	})}, []faultWatch{{identityTTopic, point(bad)}}, identityTTopic)
	require.True(t, found.Stored[0].Found, "withheld output remains in engine storage")
	expected := []string{point(good).String(), point(tie).String()}
	slices.Sort(expected)
	for _, response := range found.Lookup {
		require.Equal(t, http.StatusOK, response.Status)
	}
	require.Equal(t, expected, identityTLookupPoints(t, "/lookup", found.Lookup[0])[3:])
	require.Equal(t, expected, identityTLookupPoints(t, "/overlay/query", found.Lookup[3])[3:])
	require.NoError(t, identityTExpectPage(found, "RR3", point(good).String(), point(tie).String(),
		point(missing).String(), point(malformed).String(), point(reverse).String()))
	member := provenance.WithRequester(t.Context(), provenance.RequesterMember)
	page, err := n.rt.anvilStore.FindUTXOsForTopic(member, identityTTopic, 0, 20, false)
	require.NoError(t, err)
	require.Len(t, page, 5)
	n.restart()
	require.Equal(t, rows, bootIdentityRows(t, n.rt.overlayDir.DB()))

	n.close()
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: rollback, at: 50})
	n.boot()
	require.Greater(t, bootIdentityRecord(t, n.rt.overlayDir.DB(), point(rollback)),
		int64(binary.BigEndian.Uint64([]byte(rows["lk_identity:clock"]))))
}

func TestIdentityConversionBootGate(t *testing.T) {
	dir := t.TempDir()
	f := newIdentityTFixture(t)
	tx := f.tx(t, 85, true)
	point := identityTPoint(tx, 0)
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx})
	n := &faultNode{t: t, dir: dir, journal: &faultJournal{}}
	n.beforeOverlay = func(rt *nodeRuntime) {
		rt.runIdentityEvidencePass = func(s *lookups.IdentityLookupService) error {
			require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
			n.journal.arm(faultFullDisk, 1, nil)
			return nil
		}
	}
	n.start()
	require.True(t, n.journal.hit)
	n.journal.disarm()
	_, err := n.rt.overlayDir.DB().Get([]byte(bootIdentityMarker), nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)
	queries := []faultQuery{f.bySubject(t), identityTByPoint(t, point), identityTQuery(t, map[string]any{
		"certifierKey": hex.EncodeToString(f.certifierKey.Compressed()),
	})}
	view := n.view(queries, nil, identityTTopic)
	for _, response := range view.Lookup {
		require.Equal(t, http.StatusServiceUnavailable, response.Status)
		require.Equal(t, "3", response.RetryAfter)
	}
	require.NoError(t, identityTExpectPage(view, "RR3", point.String()))
	n.beforeOverlay = nil
	n.restart()
	require.NoError(t, identityTExpectLookup(t, n.view(queries, nil), len(queries), "RR3", point.String()))
}

func TestIdentityConversionBootDoctor(t *testing.T) {
	dir := t.TempDir()
	f := newIdentityTFixture(t)
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: f.tx(t, 86, true)})
	rt := identityEvidenceRuntime(t, dir)
	defer rt.close()
	rt.wireServices()
	for path, fragment := range map[string]string{
		"/admin/doctor": `"id":"overlay.identity_index"`,
		"/status":       `"identity_index":{"ready":true}`,
	} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if path == "/admin/doctor" {
			r.Header.Set("Authorization", "Bearer "+faultOperatorToken)
		}
		w := httptest.NewRecorder()
		rt.srv.Handler().ServeHTTP(w, r)
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), fragment)
	}
}

func TestIdentityConversionBootVerdict(t *testing.T) {
	dir := t.TempDir()
	f := newIdentityTFixture(t)
	tx := f.tx(t, 88, true)
	for len(tx.Outputs) < 9 {
		tx.AddOutput(tx.Outputs[0])
	}
	indexes := identityTPoints(tx)
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx, indexes: indexes})
	db := openIdentityEvidenceBootDB(t, dir)
	id := identityBootRevelationID(t, tx)
	for _, index := range indexes {
		suffix := bootIdentitySuffix(identityTPoint(tx, index))
		require.NoError(t, db.Put([]byte("lk_identity:v2:rid:"+suffix), []byte(id), nil))
		require.NoError(t, db.Put([]byte("lk_identity:v2:rvo:"+id+":"+suffix), nil, nil))
	}
	require.NoError(t, db.Close())
	n := newFaultNode(t, dir, nil, true)
	rows := bootIdentityRows(t, n.rt.overlayDir.DB())
	for _, index := range indexes {
		suffix := bootIdentitySuffix(identityTPoint(tx, index))
		require.JSONEq(t, `{"code":"refused"}`, rows["lk_identity:v2:wth:"+suffix])
		_, marked := rows["lk_identity:v2:nc:"+suffix]
		require.True(t, marked)
	}
	view := n.view([]faultQuery{f.bySubject(t)}, nil, identityTTopic)
	require.NoError(t, identityTExpectLookup(t, view, 1, "RR8"))
	require.NoError(t, identityTExpectPage(view, "RR8"))
}

func TestIdentityConversionBootCost(t *testing.T) {
	if testing.Short() {
		t.Skip("synthetic 10000-primary startup measurement")
	}
	for _, bad := range []int{0, 100} {
		t.Run(fmt.Sprint(bad), func(t *testing.T) {
			dir := t.TempDir()
			f := newIdentityTFixture(t)
			tx := f.tx(t, 87, true)
			db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
			require.NoError(t, err)
			for i := range 10_000 {
				tx.LockTime = uint32(i)
				identityTLegacyInsert(t, db, f, identityTLegacyRow{tx: tx, corruptItem: i < bad}, false)
			}
			require.NoError(t, db.Close())
			boot := func(label string) map[string]string {
				db := openIdentityEvidenceBootDB(t, dir)
				defer func() { require.NoError(t, db.Close()) }()
				rt := &nodeRuntime{logger: faultDebugLogger(&faultLogBuffer{})}
				defer rt.close()
				require.NoError(t, measureIdentityBootWork(t, label, func() error {
					rt.reconcileIdentityEvidence(storage.New(db), db)
					return nil
				}))
				return bootIdentityRows(t, db)
			}
			rows := boot("evidence, sweeps and conversion")
			require.NotEmpty(t, rows[bootIdentityMarker])
			require.Equal(t, rows, boot("reopen evidence, sweeps and verification"))
		})
	}
}

func TestIdentityConversionBootClearanceRequiresReleasedRules(t *testing.T) {
	for _, tc := range []struct{ name, marker string }{
		{"missing", ""},
		{"zero", `{"rules":0,"at":1}`},
		{"current", `{"rules":1,"at":1}`},
		{"unknown", `{"rules":2,"at":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			f := newIdentityTFixture(t)
			tx := f.tx(t, 89, true)
			point := identityTPoint(tx, 0)
			suffix := bootIdentitySuffix(point)
			identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx, noItem: true})
			db := openIdentityEvidenceBootDB(t, dir)
			require.NoError(t, db.Put([]byte("lk_identity:v2:wth:"+suffix), []byte(`{"code":"refused"}`), nil))
			require.NoError(t, db.Put([]byte("lk_identity:v2:nc:"+suffix), nil, nil))
			if tc.marker != "" {
				require.NoError(t, db.Put([]byte(bootIdentityMarker), []byte(tc.marker), nil))
			}
			require.NoError(t, db.Close())

			n := newFaultNode(t, dir, nil, true)
			view := n.view([]faultQuery{identityTByPoint(t, point), f.bySubject(t)}, nil)
			require.NoError(t, identityTExpectLookup(t, view, 2, "RR3"))
			rows := bootIdentityRows(t, n.rt.overlayDir.DB())
			require.JSONEq(t, `{"code":"refused"}`, rows["lk_identity:v2:wth:"+suffix])
			require.Contains(t, rows, "lk_identity:v2:nc:"+suffix)
		})
	}
}

func TestIdentityConversionBootRepairsNegativeLegacyTime(t *testing.T) {
	dir := t.TempDir()
	f := newIdentityTFixture(t)
	bad, good := f.tx(t, 90, true), f.tx(t, 91, true)
	badPoint, goodPoint := identityTPoint(bad, 0), identityTPoint(good, 0)
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: bad, at: -1}, identityTLegacyRow{tx: good, at: 40})

	n := bootIdentityConversionWithDoctor(t, dir)
	db := n.rt.overlayDir.DB()
	view := n.view([]faultQuery{f.bySubject(t)}, nil)
	require.NoError(t, identityTExpectLookup(t, view, 1, "RR3", badPoint.String(), goodPoint.String()))
	require.Contains(t, bootIdentityRows(t, db), bootIdentityMarker)
	require.EqualValues(t, 40, bootIdentityRecord(t, db, goodPoint))
	require.Greater(t, bootIdentityRecord(t, db, badPoint), int64(40))

	fields := bootIdentityDoctorFields(t, n)
	require.Equal(t, "complete", fields["outcome"])
	require.EqualValues(t, 1, fields["indexed"])
	require.EqualValues(t, 1, fields["converted"])
	require.EqualValues(t, 0, fields["transient"])
}

func bootIdentityConversionWithDoctor(t *testing.T, dir string) *faultNode {
	t.Helper()
	rt := identityEvidenceRuntime(t, dir)
	t.Cleanup(rt.close)
	rt.wireServices()
	return &faultNode{t: t, rt: rt, handler: rt.srv.Handler()}
}

func bootIdentityDoctorFields(t *testing.T, n *faultNode) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
	r.Header.Set("Authorization", "Bearer "+faultOperatorToken)
	w := httptest.NewRecorder()
	n.handler.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	var report doctor.Report
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &report))
	i := slices.IndexFunc(report.Results, func(result doctor.Result) bool { return result.ID == doctor.IdentityIndexID })
	require.NotEqual(t, -1, i)
	require.NotEmpty(t, report.Results[i].Fields, "%+v", report.Results[i])
	return report.Results[i].Fields
}

func TestIdentityConversionBootWithholdsWriteRefusal(t *testing.T) {
	dir := t.TempDir()
	f := newIdentityTFixture(t)
	bad, good := f.tx(t, 92, true), f.tx(t, 93, true)
	badSuffix := bootIdentitySuffix(identityTPoint(bad, 0))
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: bad}, identityTLegacyRow{tx: good})
	db := openIdentityEvidenceBootDB(t, dir)
	require.NoError(t, db.Put([]byte("lk_identity:v2:rev:"+badSuffix), []byte(`{"gen":18446744073709551615,"keys":[]}`), nil))
	require.NoError(t, db.Close())

	n := bootIdentityConversionWithDoctor(t, dir)
	view := n.view([]faultQuery{f.bySubject(t)}, nil)
	require.NoError(t, identityTExpectLookup(t, view, 1, "RR3", identityTPoint(good, 0).String()))
	rows := bootIdentityRows(t, n.rt.overlayDir.DB())
	require.Contains(t, rows, bootIdentityMarker)
	require.JSONEq(t, `{"code":"refused"}`, rows["lk_identity:v2:wth:"+badSuffix])
	require.NotContains(t, rows, "lk_identity:v2:nc:"+badSuffix)
	fields := bootIdentityDoctorFields(t, n)
	require.EqualValues(t, 1, fields["write_refused"])
	require.EqualValues(t, 0, fields["transient"])
}

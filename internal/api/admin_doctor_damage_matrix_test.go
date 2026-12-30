package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestAdminDoctorCompletionDamageMatrix(t *testing.T) {
	const poison = "private stored value"
	const service = "ls_neutral"
	families := []struct {
		name, key                       string
		identity, required, pairDamaged bool
		repairable                      bool
	}{
		{"declared_lookup", "", true, false, true, false},
		{"output", "ovl3:%[1]s:%[2]s:0", true, false, true, false},
		{"owed", "owe:%[1]s:%[2]s", false, false, true, false},
		{"beef", "beef3:%[2]s", true, true, true, false},
		{"consumed", "txco3:%[2]s", false, false, false, false},
		{"txid_index", "txi3:%[2]s:%[1]s:0", false, true, false, false},
		{"applied", "appl3:%[1]s:%[2]s", false, true, false, false},
		{"sequence", "oab:sequence", false, true, false, false},
		{"active", "oab:active", false, true, false, true},
		{"active_topic", "oab:active:topic:" + completionTestTopic, false, true, false, true},
		{"lifetime_topic", "oab:topic:" + completionTestTopic, false, true, false, false},
		{"ready", "oab:active:ready", false, true, false, true},
		{"active_list", "oab:list:", false, false, false, false},
		{"skipped", "oab:skipped", false, false, false, false},
		{"legacy_count", "oab:legacy_without_beef", false, false, false, false},
		{"sweep_marker", "", false, false, false, false},
		{"salvage_sentinel", "", false, false, false, false},
		{"recipient_marker", "", false, false, false, false},
	}
	for _, family := range families {
		for _, kind := range []string{"undecodable", "identity_mismatch", "required_absent", "read_error"} {
			t.Run(family.name+"/"+kind, func(t *testing.T) {
				switch {
				case family.name == "sweep_marker":
					t.Skip("B10 removed the production reader")
				case family.name == "salvage_sentinel":
					t.Skip("directory opener tests cover the file existence and I/O path")
				case family.name == "recipient_marker":
					t.Skip("messagebox recipient rebuild tests exercise this lookup-owned marker")
				case kind == "identity_mismatch" && !family.identity:
					t.Skip("the stored value does not encode the identity in the key")
				case kind == "required_absent" && !family.required:
					t.Skip("absence is a valid state for this record")
				}

				dir := t.TempDir()
				path := filepath.Join(dir, "overlay")
				head, err := headers.NewTestStore(filepath.Join(dir, "headers"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, head.Close()) })
				topicsDir := filepath.Join(dir, "topics")
				require.NoError(t, os.Mkdir(topicsDir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(topicsDir, completionTestTopic+".json"), []byte(`{"anvil_topic":1,"member_match":"exact","manager":"tm_neutral","service":"ls_neutral","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{"scan":"all_outputs","rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"51"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"remove"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`), 0600))

				db, err := leveldb.OpenFile(path, nil)
				require.NoError(t, err)
				store := storage.New(db)
				damaged := insertDamageMatrixPair(t, store, 1)
				healthy := insertDamageMatrixPair(t, store, 2)
				history := insertDamageMatrixPair(t, store, 3)
				_, err = store.AbandonLookup(history, storage.AbandonedLookup{ErrorClass: storage.AbandonmentDamagedParent})
				require.NoError(t, err)
				key := []byte(family.key)
				if strings.Contains(family.key, "%") {
					key = fmt.Appendf(nil, family.key, damaged.Topic, damaged.Txid)
				}
				if family.name == "declared_lookup" {
					loaded, refused := declared.LoadDir(topicsDir, v3engine.ReservedTopicNames())
					require.Empty(t, refused)
					require.Len(t, loaded, 1)
					ns := v3engine.DeclaredNamespace(damaged.Topic, loaded[0].Fingerprint)
					key = append([]byte(ns+"\x00p:"), declared.PrimaryKey(damaged.Txid, 0)...)
					require.NoError(t, store.DeleteOutput(t.Context(), &transaction.Outpoint{Txid: damaged.Txid}, damaged.Topic))
				}
				if family.name == "active_list" {
					key = append(key, 0, 0, 0, 0, 0, 0, 0, 1)
				}
				if family.name == "consumed" {
					// S8 reconstructs parent links before replay.
					for _, prefix := range []string{"appl3:", "owe:"} {
						require.NoError(t, db.Delete(fmt.Appendf(nil, "%s%s:%s", prefix, damaged.Topic, damaged.Txid), nil))
					}
				}
				switch kind {
				case "read_error":
				case "required_absent":
					require.NoError(t, db.Delete(key, nil))
				case "identity_mismatch":
					if family.name == "declared_lookup" {
						value := fmt.Appendf(nil, `{"outpoint":%q,"captures":[],"indexes":[]}`, declared.PrimaryKey(healthy.Txid, 0))
						require.NoError(t, db.Put(key, value, nil))
						break
					}
					other := fmt.Appendf(nil, "ovl3:%s:%s:0", healthy.Topic, healthy.Txid)
					if family.name == "beef" {
						other = fmt.Appendf(nil, "beef3:%s", healthy.Txid)
					}
					value, err := db.Get(other, nil)
					require.NoError(t, err)
					require.NoError(t, db.Put(key, value, nil))
				default:
					require.NoError(t, db.Put(key, []byte(poison), nil))
				}
				require.NoError(t, db.Close())

				var lookupFault *completionLookupReadFault
				var faultyLookupDB *leveldb.DB
				if family.name == "declared_lookup" && kind == "read_error" {
					lookupFault, faultyLookupDB = newCompletionLookupReadFault(t, key, []byte(poison))
				}
				var previous int
				for boot := range 2 {
					db, err := leveldb.OpenFile(path, nil)
					require.NoError(t, err)
					store := storage.NewForBoot(db)
					if kind == "read_error" {
						fault := &completionDamageReadDB{DB: db, key: key}
						switch family.name {
						case "active_topic":
							fault.scan = []byte("oab:active:topic:")
						case "lifetime_topic":
							fault.scan = []byte("oab:topic:")
						case "active_list":
							fault.scan = []byte("oab:list:")
						}
						store = storage.NewForBoot(fault)
					}
					cfg := &v3engine.Config{Storage: store, LookupDB: db, HeadersStore: head, DeclaredDir: topicsDir, BuiltinTopics: []string{}}
					if lookupFault != nil {
						cfg.LookupDB = faultyLookupDB
						cfg.OnDeclaredLoad = func(_ []declared.Loaded, _ []declared.Refused, _ map[string]*declaredlookup.LookupService, _ map[string]bool) {
							lookupFault.fail.Store(true)
						}
					}
					eng, err := v3engine.New(cfg)
					require.NoError(t, err)
					srv := completionDoctorServer(store)
					srv.admin.cfg.RepairOverlayCompletion = func(ctx context.Context) error {
						return v3engine.RepairOverlayCompletion(ctx, eng)
					}
					passes := 1
					if boot == 1 {
						passes++
					}
					for pass := range passes {
						if lookupFault != nil {
							lookupFault.fail.Store(true)
						}
						if pass == 1 {
							rec := tokenAdminRequest(srv, http.MethodPost, "/admin/doctor/overlay-completion", "token", "")
							if kind != "read_error" {
								assert.Equal(t, http.StatusNoContent, rec.Code)
							}
							assert.NotContains(t, rec.Body.String(), poison)
						}
						if lookupFault != nil {
							require.Positive(t, lookupFault.hits.Swap(0))
							// The lookup query has its own read, independent of the replay fault.
							lookupFault.fail.Store(false)
						}
						svc, ok := eng.GetLookupService(service)
						require.True(t, ok)
						answer, err := svc.Lookup(t.Context(), &lookup.LookupQuestion{Service: service, Query: []byte(`{}`)})
						require.NoError(t, err)
						var ids []string
						for _, f := range answer.Formulas {
							ids = append(ids, f.Outpoint.Txid.String())
						}
						assert.Contains(t, ids, healthy.Txid.String())
						if kind == "read_error" {
							assert.False(t, store.BeginCompletionClaim()())
							if !strings.HasPrefix(family.key, "oab:") && family.name != "consumed" {
								assert.Equal(t, 1, store.OwedCount())
							} else {
								assert.Zero(t, store.OwedCount())
							}
							row := doctorResultByID(t, completionDoctorRows(t, srv), doctor.IndexCompletionAbandonedID)
							assert.Equal(t, doctor.StatusWarn, row.Status)
							if count, readable := row.Fields["count"]; readable {
								assert.Equal(t, float64(1), count)
							}
							wire, err := json.Marshal(row)
							require.NoError(t, err)
							assert.NotContains(t, string(wire), poison)
							continue
						}
						if !family.pairDamaged {
							assert.Contains(t, ids, damaged.Txid.String())
						}
						if family.name == "declared_lookup" {
							assert.NotContains(t, ids, damaged.Txid.String())
							exists, err := db.Has(key, nil)
							require.NoError(t, err)
							assert.False(t, exists)
						}
						assert.Zero(t, store.OwedCount())
						assert.True(t, store.BeginCompletionClaim()())
						active, _, err := store.ActiveAbandonmentCounts(completionTestTopic)
						assert.NoError(t, err)
						want := 2
						if family.repairable {
							want = 1
						}
						if family.name == "active_list" {
							// Revision 3.2 D1 counts the removed row once as skipped.
							want = 0
							skipped, err := db.Get([]byte("oab:skipped"), nil)
							require.NoError(t, err)
							assert.Equal(t, binary.BigEndian.AppendUint64(nil, 1), skipped)
						}
						assert.Equal(t, want, active)
						lifetime, err := store.AbandonmentCount()
						assert.NoError(t, err)
						if boot == 0 {
							previous = lifetime
						} else {
							assert.Equal(t, previous, lifetime)
						}
						if family.name == "active_list" {
							assert.Equal(t, 1, lifetime)
						}
						assert.GreaterOrEqual(t, lifetime, active)
						row := doctorResultByID(t, completionDoctorRows(t, srv), doctor.IndexCompletionAbandonedID)
						assert.Equal(t, float64(want), row.Fields["count"])
						switch family.name {
						case "declared_lookup":
							assert.Equal(t, doctor.StatusWarn, row.Status)
							assert.EqualValues(t, "damaged_declared_record", row.Code)
						case "active_list":
							assert.Equal(t, doctor.StatusOK, row.Status)
							assert.Empty(t, row.Code)
						case "sequence", "lifetime_topic", "skipped", "legacy_count":
							assert.Equal(t, doctor.StatusWarn, row.Status)
							assert.EqualValues(t, "bookkeeping_reset", row.Code)
						default:
							assert.Equal(t, doctor.StatusWarn, row.Status)
							assert.EqualValues(t, "damaged_primary", row.Code)
						}
						wire, err := json.Marshal(row)
						require.NoError(t, err)
						assert.NotContains(t, string(wire), poison)
						assert.NotContains(t, string(wire), damaged.Txid.String())
					}
					srv.Close()
					require.NoError(t, db.Close())
				}
			})
		}
	}
}

func insertDamageMatrixPair(t *testing.T, store *storage.Storage, lockTime uint32) storage.OwedPair {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.LockTime = lockTime
	lock := script.Script{script.OpTRUE}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	pair := storage.OwedPair{Topic: completionTestTopic, Txid: *tx.TxID()}
	require.NoError(t, store.InsertOutputs(t.Context(), pair.Topic, &pair.Txid, []uint32{0}, nil, beef, nil))
	return pair
}

// completionDamageReadDB leaves healthy database reads operational while
// withholding one stored value or one specific bookkeeping iterator.
type completionDamageReadDB struct {
	*leveldb.DB
	key, scan []byte
}

var completionDamageReadError = errors.New("private stored value: read error")

func (d *completionDamageReadDB) Get(key []byte, ro *opt.ReadOptions) ([]byte, error) {
	if bytes.Equal(key, d.key) {
		return nil, completionDamageReadError
	}
	return d.DB.Get(key, ro)
}

func (d *completionDamageReadDB) Has(key []byte, ro *opt.ReadOptions) (bool, error) {
	if bytes.Equal(key, d.key) {
		return false, completionDamageReadError
	}
	return d.DB.Has(key, ro)
}

func (d *completionDamageReadDB) NewIterator(r *util.Range, ro *opt.ReadOptions) iterator.Iterator {
	if r != nil && len(d.scan) > 0 && bytes.Equal(r.Start, d.scan) {
		return iterator.NewEmptyIterator(completionDamageReadError)
	}
	return d.DB.NewIterator(r, ro)
}

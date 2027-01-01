package lookups

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func identityEventPayload(t *testing.T, tx *transaction.Transaction) (*engine.OutputAdmittedByTopic, *transaction.Outpoint) {
	t.Helper()
	beef, op := writerBEEF(t, tx)
	atomic, err := beef.AtomicBytes(&op.Txid)
	require.NoError(t, err)
	return &engine.OutputAdmittedByTopic{Topic: writerIdentityTopic, AtomicBEEF: atomic}, op
}

type identityEventStateDB struct {
	*identityWriterFaultDB
	op         *transaction.Outpoint
	state      storage.OutputState
	beforeRead func()
}

func (db identityEventStateDB) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	if string(key) != "ovl3:"+writerIdentityTopic+":"+keySuffix(db.op) {
		return db.DB.Get(key, opts)
	}
	if db.beforeRead != nil {
		db.beforeRead()
	}
	if db.state == storage.OutputAbsent {
		return nil, leveldb.ErrNotFound
	}
	return json.Marshal(map[string]any{
		"topic": writerIdentityTopic, "txid": db.op.Txid.String(), "index": db.op.Index,
		"spent": db.state == storage.OutputSpent,
	})
}

func fakeIdentityEventState(s *IdentityLookupService, op *transaction.Outpoint, state storage.OutputState) *identityEventStateDB {
	db := &identityEventStateDB{identityWriterFaultDB: &identityWriterFaultDB{DB: s.db}, op: op, state: state}
	s.writer.store = storage.NewForBoot(db)
	return db
}

func putIdentityEventRow(t *testing.T, db *leveldb.DB, key string, value []byte) {
	t.Helper()
	require.NoError(t, db.Put([]byte(key), value, nil))
}

func TestIdentityEventAdmissionTable(t *testing.T) {
	tests := []struct {
		name     string
		state    storage.OutputState
		gone     bool
		withheld bool
		publish  bool
		replay   bool
	}{
		{name: "row1_live_tombstone", state: storage.OutputLive, gone: true},
		{name: "row2_absent_tombstone", state: storage.OutputAbsent, gone: true},
		{name: "row2_spent_tombstone", state: storage.OutputSpent, gone: true},
		{name: "row3_absent", state: storage.OutputAbsent},
		{name: "row3_spent", state: storage.OutputSpent},
		{name: "row4_withheld", state: storage.OutputLive, withheld: true},
		{name: "row5_publish", state: storage.OutputLive, publish: true},
		{name: "row6_replay", state: storage.OutputLive, publish: true, replay: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newIdentityLookup(t)
			tx, want := writerCertificate(t, identityHandleType, 45)
			event, op := identityEventPayload(t, tx)
			db := fakeIdentityEventState(s, op, tt.state)
			suffix := keySuffix(op)
			if tt.gone {
				putIdentityEventRow(t, s.db, identityTombstonePrefix+suffix, []byte(`{"at":1}`))
			}
			if tt.withheld {
				require.NoError(t, s.writer.withhold(op, identityRevelationRevoked, true, writerRevision(t, s.writer)))
			}
			before := identityDBRows(t, s.db, nil)
			require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
			rows := identityDBRows(t, s.db, nil)
			switch {
			case tt.publish:
				rec := decodeIdentityRecord([]byte(rows[identityItemPrefix+suffix]), suffix)
				require.Equal(t, identityRecordV2Kind, rec.kind)
				want.AdmittedAt, want.Tiebreak = rec.v2.AdmittedAt, suffix
				body, _, err := encodeIdentityRecord(want)
				require.NoError(t, err)
				require.Equal(t, string(body), rows[identityItemPrefix+suffix])
				if tt.replay {
					s.writer.clock.now = func() int64 { return rec.v2.AdmittedAt + 100 }
					db.failBatch = true
					require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
					require.Equal(t, rows, identityDBRows(t, s.db, nil))
				}
			case tt.state == storage.OutputLive && tt.gone:
				before[identityWithheldPrefix+suffix] = `{"code":"replayed_after_spend"}`
				require.Equal(t, before, rows)
			default:
				require.Equal(t, before, rows)
			}
		})
	}
}

func TestIdentityEventRetriesRevisionConflict(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		s := newIdentityLookup(t)
		tx, _ := writerCertificate(t, identityHandleType, 44)
		event, op := identityEventPayload(t, tx)
		db := fakeIdentityEventState(s, op, storage.OutputLive)
		var reads uint64
		db.beforeRead = func() {
			reads++
			if reads == 1 || persistent {
				putIdentityEventRow(t, s.db, "seq:"+writerIdentityTopic, binary.BigEndian.AppendUint64(nil, reads))
			}
		}
		err := s.OutputAdmittedByTopic(t.Context(), event)
		require.EqualValues(t, 2, reads)
		rows := identityWriterRows(t, s.db)
		if persistent {
			require.ErrorAs(t, err, new(*identityRevisionConflict))
			require.Empty(t, rows)
		} else {
			require.NoError(t, err)
			require.Contains(t, rows, identityItemPrefix+keySuffix(op))
		}
	}
}

func TestIdentityEventRefusals(t *testing.T) {
	for _, code := range []identityWithholdCode{identityNotIdentity, identityRefused} {
		t.Run(string(code), func(t *testing.T) {
			s := newIdentityLookup(t)
			lock := script.Script{script.OpTRUE}
			tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1})
			if code == identityRefused {
				// An otherwise valid identity is refused when the output limit is exceeded.
				tx, _ = writerCertificate(t, identityHandleType, 46)
				for i := 0; i < 8; i++ {
					tx.AddOutput(tx.Outputs[0])
				}
			}
			event, op := identityEventPayload(t, tx)
			fakeIdentityEventState(s, op, storage.OutputLive)
			require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
			rows := identityWriterRows(t, s.db)
			require.Equal(t, map[string]string{
				identityWithheldPrefix + keySuffix(op):   `{"code":"` + string(code) + `"}`,
				identityNotCurrentPrefix + keySuffix(op): "",
			}, rows)
		})
	}
}

type interruptedIdentityCheck struct {
	context.Context
	started bool
}

func (ctx *interruptedIdentityCheck) Err() error {
	if ctx.started {
		return context.Canceled
	}
	ctx.started = true
	return nil
}

func TestIdentityEventTransientCheck(t *testing.T) {
	s := newIdentityLookup(t)
	tx, _ := writerCertificate(t, identityHandleType, 52)
	event, op := identityEventPayload(t, tx)
	fakeIdentityEventState(s, op, storage.OutputLive)
	ctx := &interruptedIdentityCheck{Context: t.Context()}
	require.ErrorIs(t, s.OutputAdmittedByTopic(ctx, event), context.Canceled)
	require.Empty(t, identityWriterRows(t, s.db))
}

func TestIdentityEventWithheldReplay(t *testing.T) {
	s := newReadyIdentityLookup(t)
	tx, rec := writerCertificate(t, identityHandleType, 47)
	event, op := identityEventPayload(t, tx)
	beef, _ := writerBEEF(t, tx)
	require.NoError(t, s.writer.store.InsertOutputs(t.Context(), writerIdentityTopic, &op.Txid, []uint32{0}, nil, beef, nil))
	rev := writerRevision(t, s.writer)
	require.NoError(t, s.writer.write(op, rec, rev, false))
	require.NoError(t, s.writer.withhold(op, identityRevelationRevoked, true, rev))
	before := identityDBRows(t, s.db, nil)
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
	require.Equal(t, before, identityDBRows(t, s.db, nil))
	q, err := json.Marshal(topics.IdentityLookupQuery{IdentityKey: rec.IdentityKey})
	require.NoError(t, err)
	answer, err := s.selectIdentity(t.Context(), &lookup.LookupQuestion{Service: topics.IdentityLookupServiceName, Query: q})
	require.NoError(t, err)
	require.Empty(t, answer.Formulas)
}

func TestIdentityEventAdmissionUpgradeAndBootReplay(t *testing.T) {
	s := newIdentityLookup(t)
	tx, rec := writerCertificate(t, identityHandleType, 48)
	event, op := identityEventPayload(t, tx)
	fakeIdentityEventState(s, op, storage.OutputLive)
	key := identityItemPrefix + keySuffix(op)
	body, err := json.Marshal(identityRecord{IdentityKey: rec.IdentityKey, AdmittedAt: 8})
	require.NoError(t, err)
	putIdentityEventRow(t, s.db, key, body)
	before := identityDBRows(t, s.db, nil)
	require.NoError(t, s.OutputAdmittedByTopic(overlayctx.WithBootAdmission(t.Context()), event))
	require.Equal(t, before, identityDBRows(t, s.db, nil))
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
	rows := identityDBRows(t, s.db, nil)
	upgraded := decodeIdentityRecord([]byte(rows[key]), keySuffix(op))
	require.Equal(t, identityRecordV2Kind, upgraded.kind)
	require.NoError(t, s.db.Delete([]byte(identityKeyIndexPrefix+rec.IdentityKey+":"+keySuffix(op)), nil))
	s.writer.clock.now = func() int64 { return upgraded.v2.AdmittedAt + 100 }
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
	require.Equal(t, rows[key], identityDBRows(t, s.db, nil)[key])
}

func TestIdentityEventEvictionTable(t *testing.T) {
	for _, tt := range []struct {
		name       string
		state      storage.OutputState
		badRID     bool
		missingRID bool
	}{
		{name: "row8_live", state: storage.OutputLive},
		{name: "row9_spent", state: storage.OutputSpent},
		{name: "row9_absent", state: storage.OutputAbsent},
		{name: "row9_absent_corrupt_rid", state: storage.OutputAbsent, badRID: true},
		{name: "row9_absent_missing_rid", state: storage.OutputAbsent, missingRID: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newIdentityLookup(t)
			op := admitWriterOutput(t, s.writer, 49)
			require.NoError(t, s.writer.write(op, identityRecordFixture(), writerRevision(t, s.writer), false))
			suffix := keySuffix(op)
			rid := identityRIDPrefix + suffix
			if tt.badRID {
				putIdentityEventRow(t, s.db, rid, []byte("bad"))
				putIdentityEventRow(t, s.db, identityRVOPrefix+strings.Repeat("a", 64)+":"+suffix, nil)
			}
			if tt.missingRID {
				require.NoError(t, s.db.Delete([]byte(rid), nil))
			}
			unrelated := identityRVOPrefix + strings.Repeat("b", 64) + ":" + op.Txid.String() + ":1"
			putIdentityEventRow(t, s.db, unrelated, nil)
			before := identityDBRows(t, s.db, nil)
			fakeIdentityEventState(s, op, tt.state)
			require.NoError(t, s.OutputEvicted(t.Context(), op))
			rows := identityDBRows(t, s.db, nil)
			if tt.state == storage.OutputLive {
				require.Equal(t, before, rows)
				return
			}
			rows = identityWriterRows(t, s.db)
			require.Contains(t, rows, unrelated)
			require.NotContains(t, rows, rid)
			gone := identityTombstonePrefix + suffix
			if tt.state == storage.OutputSpent {
				_, ok := decodeIdentityTombstone([]byte(rows[gone]))
				require.True(t, ok)
				delete(rows, gone)
			}
			for key := range rows {
				if tt.missingRID && strings.HasPrefix(key, identityRVOPrefix) {
					continue
				}
				require.NotContains(t, key, ":"+suffix)
			}
			if tt.missingRID {
				require.Len(t, rows, 3) // clock plus both rvo rows
			}
		})
	}
}

func TestIdentityEventRejectNegativeTombstone(t *testing.T) {
	s := newIdentityLookup(t)
	op := admitWriterOutput(t, s.writer, 50)
	require.NoError(t, s.writer.write(op, identityRecordFixture(), writerRevision(t, s.writer), false))
	before := identityDBRows(t, s.db, nil)
	require.Error(t, s.writer.remove(op, &identityTombstone{At: -1}, writerRevision(t, s.writer), true))
	require.Equal(t, before, identityDBRows(t, s.db, nil))
}

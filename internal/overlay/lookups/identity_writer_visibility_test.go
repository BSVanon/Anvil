package lookups

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func publicWriterRecord(t *testing.T, w *identityWriter, seed byte) (*transaction.Outpoint, identityRecordV2) {
	t.Helper()
	tx, rec := writerCertificate(t, identityHandleType, seed)
	beef, op := writerBEEF(t, tx)
	ctx := provenance.WithIngress(t.Context(), provenance.IngressPublic)
	require.NoError(t, w.store.InsertOutputs(ctx, writerIdentityTopic, tx.TxID(), []uint32{0}, nil, beef, nil))
	return op, rec
}

func writerRecord(t *testing.T, w *identityWriter, op *transaction.Outpoint) *identityRecordV2 {
	t.Helper()
	_, record, _, err := w.load(keySuffix(op))
	require.NoError(t, err)
	require.Equal(t, identityRecordV2Kind, record.kind)
	return record.v2
}

func writerEvidenceKeys(t *testing.T, w *identityWriter, op *transaction.Outpoint) (rid, rvo, rgone string) {
	t.Helper()
	suffix := keySuffix(op)
	rid = identityRIDPrefix + suffix
	id, err := w.db.Get([]byte(rid), nil)
	require.NoError(t, err)
	require.Len(t, id, 64)
	return rid, identityRVOPrefix + string(id) + ":" + suffix, identityGonePrefix + string(id)
}

func TestIdentityMarkKeyGrammar(t *testing.T) {
	txid := strings.Repeat("a", 64)
	for _, prefix := range []string{"lk_identity:v2:wth:", "lk_identity:v2:nc:", "lk_identity:gone:"} {
		for _, suffix := range []string{txid + ":0", txid + ":4294967295"} {
			gotPrefix, gotSuffix, ok := parseIdentityMarkKey(prefix + suffix)
			require.True(t, ok)
			require.Equal(t, prefix, gotPrefix)
			require.Equal(t, suffix, gotSuffix)
			require.False(t, isIdentityServingKey(prefix+suffix, suffix))
		}
		for _, suffix := range []string{txid + ":01", txid + ":+1", txid + ":-1", txid + ":4294967296",
			txid + ":0:1", txid + ":", txid, txid[1:] + ":0", strings.ToUpper(txid) + ":0"} {
			_, _, ok := parseIdentityMarkKey(prefix + suffix)
			require.False(t, ok, prefix+suffix)
		}
	}
	for _, prefix := range []string{"lk_identity:wth:", "lk_identity:nc:", "lk_identity:v2:gone:"} {
		_, _, ok := parseIdentityMarkKey(prefix + txid + ":0")
		require.False(t, ok)
	}
}

func TestIdentityWriterVisibilityAtomic(t *testing.T) {
	for _, clearing := range []bool{false, true} {
		name := "withhold"
		if clearing {
			name = "clear"
		}
		t.Run(name, func(t *testing.T) {
			w := openIdentityWriter(t, t.TempDir())
			op, rec := publicWriterRecord(t, w, 30)
			require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
			if clearing {
				require.NoError(t, w.withhold(op, identityRefused, true, writerRevision(t, w)))
			}
			fault := writerFaultDB(w)
			assertVisibility := func(withheld bool) {
				t.Helper()
				rows := identityWriterRows(t, w.db)
				_, mark := rows[identityWithheldPrefix+keySuffix(op)]
				handle := false
				for key := range rows {
					handle = handle || strings.HasPrefix(key, identityHandlePrefix)
				}
				require.Equal(t, withheld, mark)
				require.Equal(t, !withheld, handle)
			}
			mutate := func() error {
				rev := writerRevision(t, w)
				if clearing {
					return w.clear(op, rec, rev)
				}
				return w.withhold(op, identityRefused, true, rev)
			}
			assertVisibility(clearing)
			before := identityWriterRows(t, w.db)
			fault.failBatch = true
			require.ErrorIs(t, mutate(), errIdentityWriterTestIO)
			require.Equal(t, 1, fault.writes)
			require.Equal(t, before, identityWriterRows(t, w.db))
			assertVisibility(clearing)

			fault.failBatch = false
			fault.afterWrite = func() error {
				assertVisibility(!clearing)
				return errIdentityWriterTestIO
			}
			require.ErrorIs(t, mutate(), errIdentityWriterTestIO)
			require.Equal(t, 2, fault.writes)
			assertVisibility(!clearing)
		})
	}
}

func TestIdentityWriterVisibilityLifecycle(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	op, rec := publicWriterRecord(t, w, 31)
	fault := writerFaultDB(w)
	rec.Fields["large"] = strings.Repeat("z", identityRecordLimit)
	rev := writerRevision(t, w)
	require.NoError(t, w.write(op, rec, rev, false))
	first := writerRecord(t, w, op).AdmittedAt
	suffix := keySuffix(op)
	rid, rvo, _ := writerEvidenceKeys(t, w, op)
	side := identitySideKey("large", suffix)
	before := identityWriterRows(t, w.db)
	require.Contains(t, before, side)
	firstServing := assertIdentityServingSet(t, w, op)
	require.Contains(t, firstServing.Keys, side)
	require.ErrorIs(t, w.withhold(op, "other", true, rev), errIdentityWithholdCode)
	require.Equal(t, before, identityWriterRows(t, w.db))

	for i, code := range []identityWithholdCode{identityReplayedAfterSpend, identityRevelationRevoked, identityNotIdentity, identityRefused} {
		notCurrent := i%2 == 1
		require.NoError(t, w.withhold(op, code, notCurrent, rev))
		base := map[string]string{
			rid: before[rid], rvo: before[rvo], identityClockKey: before[identityClockKey],
			identityWithheldPrefix + suffix: `{"code":"` + string(code) + `"}`,
		}
		if notCurrent {
			base[identityNotCurrentPrefix+suffix] = ""
		}
		require.Equal(t, base, identityWriterRows(t, w.db))

		withheldRows := identityDBRows(t, w.db, nil)
		for _, keepTime := range []bool{false, true} {
			writes, clock := fault.writes, w.clock.value
			incoming := rec
			incoming.AdmittedAt = first + 100
			require.ErrorIs(t, w.write(op, incoming, rev, keepTime), errIdentityWithheld, "keepTime=%t", keepTime)
			require.Equal(t, writes, fault.writes)
			require.Equal(t, clock, w.clock.value)
			require.Equal(t, withheldRows, identityDBRows(t, w.db, nil))
			rows := identityWriterRows(t, w.db)
			for key := range rows {
				require.False(t, isIdentityServingKey(key, suffix), key)
			}
		}

		require.NoError(t, w.clear(op, rec, rev))
		after := identityWriterRows(t, w.db)
		require.NotContains(t, after, identityWithheldPrefix+suffix)
		require.NotContains(t, after, identityNotCurrentPrefix+suffix)
		require.Equal(t, before[rid], after[rid])
		require.Contains(t, after, rvo)
		require.Equal(t, before[side], after[side])
		current := writerRecord(t, w, op)
		require.Greater(t, current.AdmittedAt, first)
		expected, err := identityIndexKeys(op, *current, nil, identityHandleDigest(*current))
		require.NoError(t, err)
		// The large value is omitted from the record but still has both indexes.
		order, err := identityOrderKey(current.AdmittedAt, op)
		require.NoError(t, err)
		expected[identityV2Prefix+"att:"+identityDigest("large\x00"+rec.Fields["large"])+":"+string(order)] = nil
		expected[side] = nil
		require.Equal(t, expected.sorted(), assertIdentityServingSet(t, w, op).Keys)
		first, before = current.AdmittedAt, after
	}
}

func TestIdentityWriterDropRevokedEvidence(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	op, rec := publicWriterRecord(t, w, 32)
	rid, rvo, rgone := writerEvidenceKeys(t, w, op)
	other := strings.Repeat("a", 64) + ":0"
	id := strings.TrimPrefix(rgone, identityGonePrefix)
	require.NoError(t, w.db.Put([]byte(identityRIDPrefix+other), []byte(id), nil))
	require.NoError(t, w.db.Put([]byte(identityRVOPrefix+id+":"+other), nil, nil))
	require.NoError(t, w.db.Put([]byte(identityPendingPrefix+keySuffix(op)), nil, nil))
	rev := writerRevision(t, w)
	require.NoError(t, w.write(op, rec, rev, false))
	before := identityWriterRows(t, w.db)
	require.ErrorIs(t, w.dropEvidence(op, rev), errIdentityWriterEvidence)
	require.Equal(t, before, identityWriterRows(t, w.db))

	require.NoError(t, w.db.Put([]byte(rgone), []byte(`{"at":321}`), nil))
	before = identityWriterRows(t, w.db)
	fault := writerFaultDB(w)
	fault.failBatch = true
	rev = writerRevision(t, w)
	require.ErrorIs(t, w.dropEvidence(op, rev), errIdentityWriterTestIO)
	require.Equal(t, before, identityWriterRows(t, w.db))
	fault.failBatch = false
	require.NoError(t, w.dropEvidence(op, rev))
	delete(before, rid)
	delete(before, rvo)
	require.Equal(t, before, identityWriterRows(t, w.db))
}

func TestIdentityWriterEvictionOptions(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	op, rec := publicWriterRecord(t, w, 33)
	rev := writerRevision(t, w)
	require.NoError(t, w.write(op, rec, rev, false))
	rid, rvo, rgone := writerEvidenceKeys(t, w, op)
	suffix := keySuffix(op)
	fault := writerFaultDB(w)
	rev = writerRevision(t, w)
	before := identityWriterRows(t, w.db)
	want := map[string]string{identityClockKey: before[identityClockKey], identityTombstonePrefix + suffix: `{"at":123}`}
	fault.failBatch = true
	require.ErrorIs(t, w.remove(op, &identityTombstone{At: 123}, rev, true), errIdentityWriterTestIO)
	require.Equal(t, before, identityWriterRows(t, w.db))
	fault.failBatch = false
	require.NoError(t, w.remove(op, &identityTombstone{At: 123}, rev, true))
	require.Equal(t, 2, fault.writes)
	after := identityWriterRows(t, w.db)
	require.NotContains(t, after, rid)
	require.NotContains(t, after, rvo)
	require.NotContains(t, after, rgone)
	require.Equal(t, want, after)
}

func TestIdentityWriterKeepConversionTime(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	op, rec := publicWriterRecord(t, w, 34)
	rec.AdmittedAt = 500
	v1, err := marshalIdentityJSON(identityRecord{
		IdentityKey: rec.IdentityKey, CertifierKey: rec.CertifierKey, AdmittedAt: rec.AdmittedAt,
	})
	require.NoError(t, err)
	require.NoError(t, w.db.Put([]byte(identityItemPrefix+keySuffix(op)), v1, nil))
	fault := writerFaultDB(w)
	rev := writerRevision(t, w)
	before := identityWriterRows(t, w.db)
	fault.failBatch = true
	require.ErrorIs(t, w.write(op, rec, rev, true), errIdentityWriterTestIO)
	require.Equal(t, before, identityWriterRows(t, w.db))
	require.Zero(t, w.clock.value)
	fault.failBatch = false
	require.NoError(t, w.write(op, rec, rev, true))
	require.EqualValues(t, 500, writerRecord(t, w, op).AdmittedAt)
	require.EqualValues(t, 500, w.clock.value)
	durable, err := w.db.Get([]byte(identityClockKey), nil)
	require.NoError(t, err)
	require.Equal(t, identityClockBytes(500), durable)
	next, nextRec := publicWriterRecord(t, w, 35)
	require.NoError(t, w.write(next, nextRec, writerRevision(t, w), false))
	require.EqualValues(t, 501, writerRecord(t, w, next).AdmittedAt)
}

func TestIdentityWriterVisibilityRevisionFence(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	op, rec := publicWriterRecord(t, w, 36)
	stale := writerRevision(t, w)
	require.NoError(t, w.write(op, rec, stale, false))
	_, _, rgone := writerEvidenceKeys(t, w, op)
	require.NoError(t, w.db.Put([]byte(rgone), nil, nil))
	_, _ = publicWriterRecord(t, w, 37)
	before := identityWriterRows(t, w.db)
	require.ErrorAs(t, w.withhold(op, identityRefused, true, stale), new(*identityRevisionConflict))
	require.ErrorAs(t, w.clear(op, rec, stale), new(*identityRevisionConflict))
	require.ErrorAs(t, w.dropEvidence(op, stale), new(*identityRevisionConflict))
	require.Equal(t, before, identityWriterRows(t, w.db))
}

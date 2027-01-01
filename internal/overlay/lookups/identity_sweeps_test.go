package lookups

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestIdentityBootSweeps(t *testing.T) {
	s := newIdentityLookup(t)
	rec := identityRecordFixture()
	live, orphan := admitWriterOutput(t, s.writer, 81), admitWriterOutput(t, s.writer, 82)
	for _, op := range []*transaction.Outpoint{live, orphan} {
		require.NoError(t, s.writer.write(op, rec, writerRevision(t, s.writer), false))
	}
	orphanRows := assertIdentityServingSet(t, s.writer, orphan).Keys
	require.NoError(t, s.db.Delete([]byte(identityItemPrefix+keySuffix(orphan)), nil))
	stray := identityCertIndexPrefix + rec.CertifierKey + ":" + keySuffix(&transaction.Outpoint{Txid: chainhash.Hash{42}})
	stale := identityKeyIndexPrefix + rec.CertifierKey + ":" + keySuffix(live)
	putIdentityEventRow(t, s.db, stray, nil)
	putIdentityEventRow(t, s.db, stale, nil)
	require.NotEqual(t, rec.IdentityKey, rec.CertifierKey)

	require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
	want := identityWriterRows(t, s.db)
	for _, key := range orphanRows {
		delete(want, key)
	}
	for _, key := range []string{identityReversePrefix + keySuffix(orphan), stray, stale} {
		delete(want, key)
	}
	s.RunIdentitySweeps(t.Context())
	require.Equal(t, 3, s.IdentityEvidenceStatus().Removed)
	require.Equal(t, want, identityWriterRows(t, s.db))
	require.Equal(t, health.IdentityEvidenceComplete, s.IdentityEvidenceStatus().State)
}

func TestIdentityBootSweepsStoredAndAbsent(t *testing.T) {
	s := newIdentityLookup(t)
	op := admitWriterOutput(t, s.writer, 84)
	require.NoError(t, s.writer.write(op, identityRecordFixture(), writerRevision(t, s.writer), false))
	spendIdentityRIDOutput(t, s, op, 9)
	// An absent primary with an unreadable reverse value still owns all keys
	// derivable from its readable item, including the handle and side rows.
	missing := admitWriterOutput(t, s.writer, 85)
	require.NoError(t, s.writer.write(missing, identityRecordFixture(), writerRevision(t, s.writer), false))
	require.NoError(t, s.writer.store.DeleteOutput(t.Context(), missing, writerIdentityTopic))
	// Model an absent record whose storage evidence was already handled.
	rid, rvo, _ := writerEvidenceKeys(t, s.writer, missing)
	require.NoError(t, s.db.Delete([]byte(rid), nil))
	require.NoError(t, s.db.Delete([]byte(rvo), nil))
	putIdentityEventRow(t, s.db, identityReversePrefix+keySuffix(missing), []byte("broken"))

	require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
	evidence := make(map[string]string)
	rid, rvo, rgone := writerEvidenceKeys(t, s.writer, op)
	for _, key := range []string{rid, rvo, rgone} {
		value, err := s.db.Get([]byte(key), nil)
		require.NoError(t, err)
		evidence[key] = string(value)
	}
	s.RunIdentitySweeps(t.Context())
	after := identityWriterRows(t, s.db)
	require.Equal(t, 2, s.IdentityEvidenceStatus().Removed)
	require.Contains(t, after, identityTombstonePrefix+keySuffix(op))
	require.NotContains(t, after, identityTombstonePrefix+keySuffix(missing))
	for _, point := range []*transaction.Outpoint{op, missing} {
		require.NotContains(t, after, identityReversePrefix+keySuffix(point))
		for key := range after {
			require.False(t, isIdentityServingKey(key, keySuffix(point)), key)
		}
	}
	for key, value := range evidence {
		require.Contains(t, after, key)
		require.Equal(t, value, after[key])
	}
}

func TestIdentityBootSweepsReadFailure(t *testing.T) {
	s := newIdentityLookup(t)
	rec := identityRecordFixture()
	op := admitWriterOutput(t, s.writer, 86)
	require.NoError(t, s.writer.write(op, rec, writerRevision(t, s.writer), false))
	require.NoError(t, s.db.Delete([]byte(identityItemPrefix+keySuffix(op)), nil))
	fault := &identitySpendFaultDB{DB: s.db, failKey: "beef3:" + op.Txid.String(), fail: true}
	s.writer.store = storage.NewForBoot(fault)
	before := identityWriterRows(t, s.db)
	require.ErrorIs(t, s.RunIdentityEvidencePass(t.Context()), storage.ErrRead)
	s.RunIdentitySweeps(t.Context())
	require.Equal(t, before, identityWriterRows(t, s.db))
	require.Equal(t, health.IdentityEvidenceFailed, s.IdentityEvidenceStatus().State)

	fault.fail = false
	require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
	fault.failKey, fault.fail = "ovl3:"+writerIdentityTopic+":"+keySuffix(op), true
	stray := identityKeyIndexPrefix + rec.IdentityKey + ":" + keySuffix(&transaction.Outpoint{Txid: chainhash.Hash{27}})
	putIdentityEventRow(t, s.db, stray, nil)
	s.RunIdentitySweeps(t.Context())
	status := s.IdentityEvidenceStatus()
	require.Equal(t, health.IdentityEvidenceComplete, status.State)
	require.Equal(t, 1, status.Transient)
	require.Equal(t, 3, status.Removed)
	_, err := s.db.Get([]byte(identityReversePrefix+keySuffix(op)), nil)
	require.NoError(t, err)
	_, err = s.db.Get([]byte(stray), nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)

	fault.fail = false
	require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
	s.RunIdentitySweeps(t.Context())
	require.Equal(t, 1, s.IdentityEvidenceStatus().Removed)
	_, err = s.db.Get([]byte(identityReversePrefix+keySuffix(op)), nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)
}

func TestIdentityBootSweepsCost(t *testing.T) {
	const records = 10_000
	s := newIdentityLookup(t)
	batch := new(leveldb.Batch)
	rec := identityRecordFixture()
	for i := range records {
		op := new(transaction.Outpoint)
		binary.BigEndian.PutUint32(op.Txid[:], uint32(i+1))
		suffix := keySuffix(op)
		rec.Tiebreak, rec.AdmittedAt = suffix, int64(i+1)
		body, _, err := encodeIdentityRecord(rec)
		require.NoError(t, err)
		keys, err := identityIndexKeys(op, rec, body, identityHandleDigest(rec))
		require.NoError(t, err)
		reverse, err := json.Marshal(identityReverse{Keys: keys.sorted(), Gen: 1})
		require.NoError(t, err)
		batch.Put([]byte(identityReversePrefix+suffix), reverse)
		for key, value := range keys {
			if i%20 != 0 || key != identityItemPrefix+suffix {
				batch.Put([]byte(key), value)
			}
		}
		if i%100 == 1 {
			batch.Put([]byte(identityKeyIndexPrefix+rec.CertifierKey+":"+suffix), nil)
		}
		primary := fmt.Appendf(nil, `{"topic":%q,"txid":%q,"index":0}`, writerIdentityTopic, op.Txid.String())
		batch.Put([]byte("ovl3:"+writerIdentityTopic+":"+suffix), primary)
		if i%250 == 249 {
			require.NoError(t, s.db.Write(batch, nil))
			batch.Reset()
		}
	}
	// The measurement isolates the sweep stage from the evidence pass.
	s.evidencePass.outcome.Store(&health.IdentityEvidenceStatus{State: health.IdentityEvidenceComplete})
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	s.RunIdentitySweeps(t.Context())
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	counts := s.IdentityEvidenceStatus().IdentitySweepCounts
	require.Equal(t, health.IdentitySweepCounts{Examined: 29_100, Removed: 600}, counts)
	t.Logf("%d records swept in %v, %d bytes allocated, heap %d -> %d bytes", records, elapsed, after.TotalAlloc-before.TotalAlloc, before.HeapAlloc, after.HeapAlloc)
}

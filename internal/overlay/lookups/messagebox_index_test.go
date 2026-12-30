package lookups

import (
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// mbStoreLegacyRecord writes the MessageBox record shape used before
// messageboxRecord gained BEEFBytes.
func mbStoreLegacyRecord(t *testing.T, s *MessageBoxLookupService, identityKey, host string, admittedAt int64, payload *engine.OutputAdmittedByTopic) int64 {
	t.Helper()
	_, txid, err := loadFocusTx(payload.AtomicBEEF)
	if err != nil {
		t.Fatalf("read legacy payload: %v", err)
	}
	beef, _, _, err := transaction.ParseBeef(payload.AtomicBEEF)
	if err != nil {
		t.Fatalf("parse legacy BEEF: %v", err)
	}
	atomic, err := beef.AtomicBytes(txid)
	if err != nil {
		t.Fatalf("measure legacy BEEF: %v", err)
	}
	legacy := struct {
		IdentityKey string `json:"identityKey"`
		Host        string `json:"host"`
		AdmittedAt  int64  `json:"admittedAt"`
	}{IdentityKey: identityKey, Host: host, AdmittedAt: admittedAt}
	body, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy record: %v", err)
	}
	if err := s.db.Put(itemKey(mbItemPrefix, txid, payload.OutputIndex), body, nil); err != nil {
		t.Fatalf("store legacy record: %v", err)
	}
	if err := s.db.Put(mbIndexKey(identityKey, admittedAt, txid, payload.OutputIndex), nil, nil); err != nil {
		t.Fatalf("store legacy index: %v", err)
	}
	return int64(len(atomic))
}

func TestMessageBox_LegacyRecordUsesStoredBEEF(t *testing.T) {
	s := newMessageBoxLookup(t)
	identityPub := mbIdentity(t)
	identityHex := hex.EncodeToString(identityPub)
	tx := mbBuildTx(t, identityPub, "https://legacy.example")
	payload := mbPayload(t, s, tx, 0)
	mbStoreLegacyRecord(t, s, identityHex, "https://legacy.example", 1, payload)

	answer := mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: identityHex})
	if got := len(answer.Formulas); got != 1 {
		t.Fatalf("legacy lookup returned %d formulas, want 1", got)
	}
	if got := answer.Formulas[0].Outpoint.Txid; got != *tx.TxID() {
		t.Fatalf("legacy lookup txid = %s, want %s", got, tx.TxID())
	}
}

func TestMessageBox_LegacyAndNewRecordsRespectLimits(t *testing.T) {
	s := newMessageBoxLookup(t)
	identityPub := mbIdentity(t)
	identityHex := hex.EncodeToString(identityPub)

	legacyTx := mbBuildTx(t, identityPub, "https://legacy.example")
	legacySize := mbStoreLegacyRecord(t, s, identityHex, "https://legacy.example", 20, mbPayload(t, s, legacyTx, 0))
	newTx := mbBuildTx(t, identityPub, "https://new.example")
	newPayload := mbPayload(t, s, newTx, 0)
	newSize := int64(len(newPayload.AtomicBEEF))
	newRecord, err := json.Marshal(messageboxRecord{
		IdentityKey: identityHex,
		Host:        "https://new.example",
		AdmittedAt:  30,
		BEEFBytes:   newSize,
	})
	if err != nil {
		t.Fatalf("marshal new record: %v", err)
	}
	if err := s.db.Put(itemKey(mbItemPrefix, newTx.TxID(), 0), newRecord, nil); err != nil {
		t.Fatalf("store new record: %v", err)
	}
	if err := s.db.Put(mbIndexKey(identityHex, 30, newTx.TxID(), 0), nil, nil); err != nil {
		t.Fatalf("store new index: %v", err)
	}
	olderTx := mbBuildTx(t, identityPub, "https://older.example")
	olderPayload := mbPayload(t, s, olderTx, 0)
	olderRecord, err := json.Marshal(messageboxRecord{
		IdentityKey: identityHex,
		Host:        "https://older.example",
		AdmittedAt:  10,
		BEEFBytes:   int64(len(olderPayload.AtomicBEEF)),
	})
	if err != nil {
		t.Fatalf("marshal older record: %v", err)
	}
	if err := s.db.Put(itemKey(mbItemPrefix, olderTx.TxID(), 0), olderRecord, nil); err != nil {
		t.Fatalf("store older record: %v", err)
	}
	if err := s.db.Put(mbIndexKey(identityHex, 10, olderTx.TxID(), 0), nil, nil); err != nil {
		t.Fatalf("store older index: %v", err)
	}

	byBytes, err := s.currentRecords(identityHex, "", 10, newSize)
	if err != nil {
		t.Fatalf("byte-limited records: %v", err)
	}
	if len(byBytes) != 1 || byBytes[0].op.Txid != *newTx.TxID() {
		t.Fatalf("byte-limited records = %+v, want only the newer record", byBytes)
	}
	byCount, err := s.currentRecords(identityHex, "", 2, legacySize+newSize)
	if err != nil {
		t.Fatalf("count-limited records: %v", err)
	}
	if len(byCount) != 2 || byCount[0].op.Txid != *newTx.TxID() || byCount[1].op.Txid != *legacyTx.TxID() {
		t.Fatalf("count-limited records = %+v, want the two newest records", byCount)
	}
}

func TestMessageBox_AdmissionUsesHydratedBEEFSize(t *testing.T) {
	s := newMessageBoxLookup(t)
	identity := mbIdentity(t)
	tx := overlaytest.SpendingTx(t, mbBuildTx(t, identity, "https://stored.example").Outputs...)
	full := mbPayload(t, s, tx, 0)

	thin := transaction.NewBeefV2()
	_, err := thin.MergeRawTx(tx.Bytes(), nil)
	require.NoError(t, err)
	thinBytes, err := thin.AtomicBytes(tx.TxID())
	require.NoError(t, err)
	require.Less(t, len(thinBytes), len(full.AtomicBEEF))
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{
		Topic: full.Topic, AtomicBEEF: thinBytes,
	}))

	body, err := s.db.Get(itemKey(mbItemPrefix, tx.TxID(), 0), nil)
	require.NoError(t, err)
	var record messageboxRecord
	require.NoError(t, json.Unmarshal(body, &record))
	require.EqualValues(t, len(full.AtomicBEEF), record.BEEFBytes)
	hits, err := s.currentRecords(hex.EncodeToString(identity), "", 1, record.BEEFBytes-1)
	require.NoError(t, err)
	require.Empty(t, hits)
}

func TestMessageBox_AdmissionReplayPreservesRows(t *testing.T) {
	s := newMessageBoxLookup(t)
	identity := mbIdentity(t)
	identityHex := hex.EncodeToString(identity)
	tx := mbBuildTx(t, identity, "https://first.example")
	payload := mbPayload(t, s, tx, 0)

	start := nowUnixNano
	t.Cleanup(func() { nowUnixNano = start })
	at := int64(100)
	nowUnixNano = func() int64 { return at }
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), payload))
	key := itemKey(mbItemPrefix, tx.TxID(), 0)
	first, err := s.db.Get(key, nil)
	require.NoError(t, err)

	at = 200
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), payload))
	second, err := s.db.Get(key, nil)
	require.NoError(t, err)
	require.Equal(t, first, second)

	iter := s.db.NewIterator(util.BytesPrefix([]byte(mbIDPrefix)), nil)
	defer iter.Release()
	require.True(t, iter.Next())
	require.Equal(t, mbIndexKey(identityHex, 100, tx.TxID(), 0), iter.Key())
	require.False(t, iter.Next())
	require.NoError(t, iter.Error())

	later := mbBuildTx(t, identity, "https://later.example")
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), mbPayload(t, s, later, 0)))
	answers := mbLookup(t, s, topics.MessageBoxLookupQuery{IdentityKey: identityHex})
	require.Len(t, answers.Formulas, 2)
	require.Equal(t, *later.TxID(), answers.Formulas[0].Outpoint.Txid)
}

func TestMessageBox_RebuildRemovesStaleRecipientKeys(t *testing.T) {
	s := &MessageBoxLookupService{db: openMessageBoxDB(t)}
	identity := mbIdentity(t)
	identityHex := hex.EncodeToString(identity)
	tx := mbBuildTx(t, identity, "https://first.example")
	payload := mbPayload(t, s, tx, 0)
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), payload))

	key := itemKey(mbItemPrefix, tx.TxID(), 0)
	original, err := s.db.Get(key, nil)
	require.NoError(t, err)
	var record messageboxRecord
	require.NoError(t, json.Unmarshal(original, &record))
	staleKeys := [][]byte{
		mbIndexKey(identityHex, record.AdmittedAt+1, tx.TxID(), 0),
		mbIndexKey(hex.EncodeToString(mbIdentity(t)), record.AdmittedAt, tx.TxID(), 0),
		mbIndexKey(identityHex, record.AdmittedAt, tx.TxID(), 1),
	}
	for _, stale := range staleKeys {
		require.NoError(t, s.db.Put(stale, nil, nil))
	}

	missing := mbBuildTx(t, identity, "https://missing-index.example")
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), mbPayload(t, s, missing, 0)))
	body, err := s.db.Get(itemKey(mbItemPrefix, missing.TxID(), 0), nil)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &record))
	missingKey := mbIndexKey(identityHex, record.AdmittedAt, missing.TxID(), 0)
	require.NoError(t, s.db.Delete(missingKey, nil))

	reopened := NewMessageBoxLookupService(s.db)
	for _, stale := range staleKeys {
		_, err := s.db.Get(stale, nil)
		require.ErrorIs(t, err, leveldb.ErrNotFound)
	}
	kept, err := s.db.Get(key, nil)
	require.NoError(t, err)
	require.Equal(t, original, kept)
	_, err = s.db.Get(missingKey, nil)
	require.NoError(t, err)
	require.Len(t, mbLookup(t, reopened, topics.MessageBoxLookupQuery{IdentityKey: identityHex}).Formulas, 2)
}

package lookups

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func notifyIdentitySpend(t *testing.T, s *IdentityLookupService, op *transaction.Outpoint) {
	t.Helper()
	require.NoError(t, s.OutputSpent(t.Context(), &engine.OutputSpent{Topic: writerIdentityTopic, Outpoint: op}))
}

func TestIdentitySpendTable(t *testing.T) {
	for _, state := range []storage.OutputState{storage.OutputAbsent, storage.OutputSpent, storage.OutputLive} {
		for _, history := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/history=%v", state, history), func(t *testing.T) {
				s := newIdentityLookup(t)
				op, rec := publicWriterRecord(t, s.writer, 58)
				require.NoError(t, s.writer.write(op, rec, writerRevision(t, s.writer), false))
				keys := assertIdentityServingSet(t, s.writer, op).Keys
				fakeIdentityEventState(s, op, state)
				before := identityWriterRows(t, s.db)
				require.NoError(t, s.OutputSpent(t.Context(), &engine.OutputSpent{Topic: "other", Outpoint: op}))
				require.NoError(t, s.OutputNoLongerRetainedInHistory(t.Context(), op, "other"))
				require.Equal(t, before, identityWriterRows(t, s.db))
				if history {
					require.NoError(t, s.OutputNoLongerRetainedInHistory(t.Context(), op, writerIdentityTopic))
				} else {
					notifyIdentitySpend(t, s, op)
				}
				rows := identityWriterRows(t, s.db)
				for _, key := range keys {
					require.NotContains(t, rows, key)
				}
				require.NotContains(t, rows, identityReversePrefix+keySuffix(op))
				mark, ok := decodeIdentityTombstone([]byte(rows[identityTombstonePrefix+keySuffix(op)]))
				require.True(t, ok)
				require.Positive(t, mark.At)
				require.Equal(t, before[identityRIDPrefix+keySuffix(op)], rows[identityRIDPrefix+keySuffix(op)])
			})
		}
	}
}

func TestIdentitySpendHistoryKeepsRevocation(t *testing.T) {
	s := newIdentityLookup(t)
	op, rec := publicWriterRecord(t, s.writer, 59)
	require.NoError(t, s.writer.write(op, rec, writerRevision(t, s.writer), false))
	rid, rvo, rgone := writerEvidenceKeys(t, s.writer, op)
	require.NoError(t, s.writer.withhold(op, identityRefused, false, writerRevision(t, s.writer)))
	rows := identityWriterRows(t, s.db)
	require.Contains(t, rows, rid)
	require.Contains(t, rows, rvo)
	require.NoError(t, s.writer.store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{op}, writerIdentityTopic, &chainhash.Hash{2}))
	first := identityWriterRows(t, s.db)[rgone]
	require.NotEmpty(t, first)
	notifyIdentitySpend(t, s, op)
	require.NoError(t, s.writer.store.DeleteOutput(t.Context(), op, writerIdentityTopic))
	require.NoError(t, s.OutputNoLongerRetainedInHistory(t.Context(), op, writerIdentityTopic))
	rows = identityWriterRows(t, s.db)
	require.Equal(t, first, rows[rgone])
	require.NotContains(t, rows, rid)
	require.NotContains(t, rows, rvo)
	require.Contains(t, rows, identityTombstonePrefix+keySuffix(op))
}

func TestIdentitySpendSiblingBudget(t *testing.T) {
	s := newIdentityLookup(t)
	op, _ := publicWriterRecord(t, s.writer, 60)
	rid, rvo, rgone := writerEvidenceKeys(t, s.writer, op)
	id := strings.TrimPrefix(rgone, identityGonePrefix)
	dirty := "lk_identity:v2:dirty:" + id
	t.Run("dirty_key", func(t *testing.T) {
		prefix, parsedID, valid := parseIdentityMarkKey(dirty)
		require.True(t, valid)
		require.Equal(t, "lk_identity:v2:dirty:", prefix)
		require.Equal(t, id, parsedID)
		require.False(t, isIdentityServingKey(dirty, keySuffix(op)))
		for _, bad := range []string{dirty + ":0", prefix + strings.ToUpper(id), dirty[:len(dirty)-1]} {
			_, _, valid := parseIdentityMarkKey(bad)
			require.False(t, valid)
		}
	})
	legacy, err := json.Marshal(identityRecord{IdentityKey: identityRecordFixture().IdentityKey, AdmittedAt: 1})
	require.NoError(t, err)
	var siblings []string
	for i := range 66 {
		suffix := keySuffix(&transaction.Outpoint{Txid: chainhash.Hash{1}, Index: uint32(i)})
		siblings = append(siblings, suffix)
		putIdentityEventRow(t, s.db, identityRVOKey(id, suffix), nil)
		putIdentityEventRow(t, s.db, identityRIDPrefix+suffix, []byte(id))
		putIdentityEventRow(t, s.db, identityItemPrefix+suffix, legacy)
	}
	require.NoError(t, s.writer.store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{op}, writerIdentityTopic, &chainhash.Hash{3}))
	check := func(want int) {
		t.Helper()
		rows := identityWriterRows(t, s.db)
		count := 0
		for _, suffix := range siblings {
			require.Contains(t, rows, identityRVOKey(id, suffix))
			require.Equal(t, id, rows[identityRIDPrefix+suffix])
			if _, ok := rows[identityWithheldPrefix+suffix]; ok {
				require.JSONEq(t, `{"code":"revelation_revoked"}`, rows[identityWithheldPrefix+suffix])
				require.NotContains(t, rows, identityItemPrefix+suffix)
				count++
			}
		}
		require.Equal(t, want, count)
		require.Contains(t, rows, dirty)
		require.Empty(t, rows[dirty])
		require.NotContains(t, rows, rid)
		require.NotContains(t, rows, rvo)
	}
	notifyIdentitySpend(t, s, op)
	check(64)
	// Reintroduce the spent outpoint's evidence as a historical reinsert would.
	putIdentityEventRow(t, s.db, rid, []byte(id))
	putIdentityEventRow(t, s.db, rvo, nil)
	notifyIdentitySpend(t, s, op)
	check(66)
	before := identityWriterRows(t, s.db)[rgone]
	notifyIdentitySpend(t, s, op)
	check(66)
	require.Equal(t, before, identityWriterRows(t, s.db)[rgone])
}

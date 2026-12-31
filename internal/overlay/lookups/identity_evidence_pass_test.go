package lookups

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func seedPassLegacy(t *testing.T, s *IdentityLookupService, tx *transaction.Transaction, spent bool) *transaction.Outpoint {
	t.Helper()
	beef, op := writerBEEF(t, tx)
	blob, err := beef.Bytes()
	require.NoError(t, err)
	row, err := json.Marshal(map[string]any{"topic": writerIdentityTopic, "txid": op.Txid.String(), "index": op.Index, "spent": spent})
	require.NoError(t, err)
	putIdentityEventRow(t, s.db, "ovl3:"+writerIdentityTopic+":"+keySuffix(op), row)
	putIdentityEventRow(t, s.db, "beef3:"+op.Txid.String(), blob)
	return op
}

func TestIdentityEvidencePassSpentStored(t *testing.T) {
	for _, annotated := range []bool{false, true} {
		t.Run(fmt.Sprint(annotated), func(t *testing.T) {
			s := newIdentityLookup(t)
			tx, _ := writerCertificate(t, identityHandleType, 70)
			op := seedPassLegacy(t, s, tx, true)
			id, err := identityRevelationIDFromScript(*tx.Outputs[0].LockingScript)
			require.NoError(t, err)
			rid, rvo, gone := identityRIDPrefix+keySuffix(op), identityRVOKey(id, keySuffix(op)), identityGonePrefix+id
			if annotated {
				putIdentityEventRow(t, s.db, rid, []byte(id))
				putIdentityEventRow(t, s.db, rvo, nil)
			}
			db := writerFaultDB(s.writer)
			db.afterWrite = func() error {
				rows := identityWriterRows(t, s.db)
				require.Equal(t, id, rows[rid])
				require.Contains(t, rows, rvo)
				require.Contains(t, rows, gone)
				return nil
			}
			_, err = s.runEvidencePass(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, db.writes)
			require.Contains(t, identityWriterRows(t, s.db), gone)
		})
	}
}

func TestIdentityEvidencePassRefusals(t *testing.T) {
	s := newIdentityLookup(t)
	tx, rec := writerCertificate(t, identityHandleType, 78)
	event, sibling := insertIdentityRIDOutput(t, s, tx)
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
	siblingRID, _, siblingGone := writerEvidenceKeys(t, s.writer, sibling)

	checked, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
	require.Equal(t, topics.Admit, verdict.Kind)
	noKeyring := *checked.Cert
	noKeyring.Keyring = nil
	body, err := json.Marshal(&noKeyring)
	require.NoError(t, err)
	key, _ := ec.PrivateKeyFromBytes([]byte{3})
	sw, err := wallet.NewCompletedProtoWallet(key)
	require.NoError(t, err)
	pd := pushdrop.PushDrop{Wallet: sw}
	lock, err := pd.Lock(t.Context(), [][]byte{body}, wallet.Protocol{
		SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "identity",
	}, "1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
	require.NoError(t, err)
	without := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 1, LockingScript: lock})
	nine := make([]*transaction.TransactionOutput, 9)
	for i := range nine {
		nine[i] = tx.Outputs[0]
	}
	var refused []string
	for _, bad := range []*transaction.Transaction{without, overlaytest.SpendingTx(t, nine...)} {
		_, verdict := topics.CheckIdentityOutput(t.Context(), bad, 0)
		require.Equal(t, topics.Refused, verdict.Kind)
		op := seedPassLegacy(t, s, bad, true)
		suffix := keySuffix(op)
		legacy, err := json.Marshal(identityRecord{IdentityKey: rec.IdentityKey, AdmittedAt: 1})
		require.NoError(t, err)
		putIdentityEventRow(t, s.db, identityItemPrefix+suffix, legacy)
		refused = append(refused, suffix)
	}
	result, err := s.runEvidencePass(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, result.NotIdentity)
	rows := identityWriterRows(t, s.db)
	for _, suffix := range refused {
		require.JSONEq(t, `{"code":"not_identity"}`, rows[identityWithheldPrefix+suffix])
		require.NotContains(t, rows, identityRIDPrefix+suffix)
		require.NotContains(t, rows, identityItemPrefix+suffix)
		for key := range rows {
			require.False(t, strings.HasPrefix(key, identityRVOPrefix) && strings.HasSuffix(key, ":"+suffix))
			require.False(t, strings.HasPrefix(key, identityGonePrefix))
		}
	}
	require.Contains(t, rows, siblingRID)
	require.Contains(t, rows, identityItemPrefix+keySuffix(sibling))
	require.NotContains(t, rows, siblingGone)
	require.NotContains(t, rows, identityWithheldPrefix+keySuffix(sibling))
}

func TestIdentityEvidencePassUnresolved(t *testing.T) {
	s := newIdentityLookup(t)
	tx, _ := writerCertificate(t, identityHandleType, 79)
	op := seedPassLegacy(t, s, tx, true)
	suffix := keySuffix(op)
	pending := identityPendingPrefix + suffix
	putIdentityEventRow(t, s.db, pending, nil)
	beefKey := "beef3:" + op.Txid.String()
	valid, err := s.db.Get([]byte(beefKey), nil)
	require.NoError(t, err)
	putIdentityEventRow(t, s.db, beefKey, []byte("unreadable"))
	for boot := 1; boot <= 9; boot++ {
		result, err := s.runEvidencePass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, result.Unresolved)
		require.Equal(t, boot >= 8, result.PermanentlyUnresolved == 1)
		rows := identityWriterRows(t, s.db)
		require.JSONEq(t, fmt.Sprintf(`{"boots":%d}`, boot), rows[identityUnresolvedPrefix+suffix])
		require.NotContains(t, rows, identityRIDPrefix+suffix)
		require.NotContains(t, rows, identityReversePrefix+suffix)
		require.Contains(t, rows, pending)
	}
	putIdentityEventRow(t, s.db, beefKey, valid)
	result, err := s.runEvidencePass(t.Context())
	require.NoError(t, err)
	require.Zero(t, result.Unresolved)
	require.Equal(t, 1, result.Promoted)
	rows := identityWriterRows(t, s.db)
	require.NotContains(t, rows, identityUnresolvedPrefix+suffix)
	require.NotContains(t, rows, pending)
}

func TestIdentityEvidencePassRepair(t *testing.T) {
	for _, spent := range []bool{false, true} {
		for _, mode := range []string{"flipped", "malformed", "other_id"} {
			t.Run(fmt.Sprintf("%s/spent=%v", mode, spent), func(t *testing.T) {
				s := newIdentityLookup(t)
				tx, _ := writerCertificate(t, identityHandleType, 81)
				other, _ := writerCertificate(t, identityHandleType, 82)
				_, otherOp := insertIdentityRIDOutput(t, s, other)
				otherRID, otherRVO, otherGone := writerEvidenceKeys(t, s.writer, otherOp)
				otherID := identityWriterRows(t, s.db)[otherRID]
				op := seedPassLegacy(t, s, tx, spent)
				suffix := keySuffix(op)
				id, err := identityRevelationIDFromScript(*tx.Outputs[0].LockingScript)
				require.NoError(t, err)
				wrong := map[string]string{"flipped": flipIdentityRIDBit(t, id), "malformed": "bad", "other_id": otherID}[mode]
				putIdentityEventRow(t, s.db, identityRIDPrefix+suffix, []byte(wrong))
				putIdentityEventRow(t, s.db, identityRVOKey(id, suffix), nil)
				stray := identityRVOKey(flipIdentityRIDBit(t, otherID), suffix)
				require.NotEqual(t, identityRVOKey(wrong, suffix), stray)
				putIdentityEventRow(t, s.db, stray, nil)
				before := identityRIDMismatch.Load()
				result, err := s.runEvidencePass(t.Context())
				require.NoError(t, err)
				require.Equal(t, 1, result.Repaired)
				require.Equal(t, before+1, identityRIDMismatch.Load())
				rows := identityWriterRows(t, s.db)
				require.Equal(t, id, rows[identityRIDPrefix+suffix])
				require.Contains(t, rows, identityRVOKey(id, suffix))
				require.NotContains(t, rows, stray)
				require.NotContains(t, rows, identityRVOKey(wrong, suffix))
				require.Contains(t, rows, otherRVO)
				require.NotContains(t, rows, otherGone)
				_, revoked := rows[identityGonePrefix+id]
				require.Equal(t, spent, revoked)
				for key := range rows {
					if strings.HasPrefix(key, identityGonePrefix) {
						require.Equal(t, identityGonePrefix+id, key)
					}
				}
			})
		}
	}
}

func TestIdentityEvidencePassBatchBoundaries(t *testing.T) {
	t.Run("restart", func(t *testing.T) {
		seed := newIdentityLookup(t)
		tx, _ := writerCertificate(t, identityHandleType, 88)
		spent := seedPassLegacy(t, seed, tx, true)
		pending := identityPendingPrefix + keySuffix(spent)
		putIdentityEventRow(t, seed.db, pending, nil)
		id, err := identityRevelationIDFromScript(*tx.Outputs[0].LockingScript)
		require.NoError(t, err)
		dirty := identityDirtyPrefix + id
		putIdentityEventRow(t, seed.db, dirty, nil)
		uv := identityUnresolvedPrefix + keySuffix(spent)
		putIdentityEventRow(t, seed.db, uv, []byte(`{"boots":2}`))
		for i := range 65 {
			out := *tx.Outputs[0]
			out.Satoshis += uint64(i) + 1
			_, sibling := insertIdentityRIDOutput(t, seed, overlaytest.SpendingTx(t, &out))
			if i == 0 {
				putIdentityEventRow(t, seed.db, identityRIDPrefix+keySuffix(sibling), []byte("bad"))
			}
		}
		refused := seedPassLegacy(t, seed, overlaytest.SpendingTx(t, &transaction.TransactionOutput{
			LockingScript: &script.Script{script.OpTRUE},
		}), false)
		orphanTx, _ := writerCertificate(t, identityHandleType, 89)
		_, orphan := insertIdentityRIDOutput(t, seed, orphanTx)
		orphanRID, orphanRVO, orphanGone := writerEvidenceKeys(t, seed.writer, orphan)
		require.NoError(t, seed.writer.store.DeleteOutput(t.Context(), orphan, writerIdentityTopic))
		initial := identityDBRows(t, seed.db, nil)
		canonical := func(s *IdentityLookupService) map[string]string {
			t.Helper()
			rows := identityDBRows(t, s.db, nil)
			for key, body := range rows {
				if strings.HasPrefix(key, identityGonePrefix) {
					var mark map[string]json.RawMessage
					require.NoError(t, json.Unmarshal([]byte(body), &mark))
					delete(mark, "at")
					normalized, err := json.Marshal(mark)
					require.NoError(t, err)
					rows[key] = string(normalized)
				}
			}
			return rows
		}
		fault := writerFaultDB(seed.writer)
		result, err := seed.runEvidencePass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, result.PendingResolved)
		require.Equal(t, 1, result.Orphans)
		require.Equal(t, 65, result.SiblingsWithheld)
		require.Equal(t, 8, fault.writes)
		boundaries := fault.writes
		want := canonical(seed)
		require.Contains(t, want, orphanGone)
		require.Contains(t, want, dirty)
		require.NotContains(t, want, orphanRID)
		require.NotContains(t, want, orphanRVO)
		require.NotContains(t, want, pending)
		require.NotContains(t, want, uv)
		require.Contains(t, want, identityWithheldPrefix+keySuffix(refused))
		for stop := 1; stop <= boundaries; stop++ {
			t.Run(fmt.Sprint(stop), func(t *testing.T) {
				s := newIdentityLookup(t)
				for key, value := range initial {
					putIdentityEventRow(t, s.db, key, []byte(value))
				}
				db := writerFaultDB(s.writer)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				db.afterWrite = func() error {
					if db.writes == stop {
						cancel()
					}
					return nil
				}
				_, err := s.runEvidencePass(ctx)
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, stop, db.writes)
				_, err = s.runEvidencePass(t.Context())
				require.NoError(t, err)
				require.Equal(t, want, canonical(s))
				before := db.writes
				_, err = s.runEvidencePass(t.Context())
				require.NoError(t, err)
				require.Equal(t, before, db.writes)
			})
		}
	})
	t.Run("completed_spend", func(t *testing.T) {
		s := newIdentityLookup(t)
		tx, _ := writerCertificate(t, identityHandleType, 90)
		_, op := insertIdentityRIDOutput(t, s, tx)
		rid, rvo, gone := writerEvidenceKeys(t, s.writer, op)
		eng, spend := identitySpendEngine(t, s, s.writer.store, op)
		_, err := eng.Submit(t.Context(), spend, engine.SubmitModeHistorical, nil)
		require.NoError(t, err)
		_, err = s.runEvidencePass(t.Context())
		require.NoError(t, err)
		rows := identityWriterRows(t, s.db)
		require.Contains(t, rows, gone)
		require.NotContains(t, rows, rid)
		require.NotContains(t, rows, rvo)
	})
}

func TestIdentityEvidencePassOrphanAndPending(t *testing.T) {
	for _, state := range []string{"spent", "absent", "unreadable"} {
		t.Run(state, func(t *testing.T) {
			s := newIdentityLookup(t)
			tx, _ := writerCertificate(t, identityHandleType, 91)
			_, op := insertIdentityRIDOutput(t, s, tx)
			rid, rvo, gone := writerEvidenceKeys(t, s.writer, op)
			if state == "absent" {
				require.NoError(t, s.writer.store.DeleteOutput(t.Context(), op, writerIdentityTopic))
			} else {
				require.NoError(t, s.db.Delete([]byte(rid), nil))
				require.NoError(t, s.db.Delete([]byte(rvo), nil))
				spendIdentityRIDOutput(t, s, op, 7)
				require.Contains(t, identityWriterRows(t, s.db), identityPendingPrefix+keySuffix(op))
				if state == "unreadable" {
					putIdentityEventRow(t, s.db, "ovl3:"+writerIdentityTopic+":"+keySuffix(op), []byte("bad"))
				}
			}
			require.NotContains(t, identityWriterRows(t, s.db), gone)
			result, err := s.runEvidencePass(t.Context())
			require.NoError(t, err)
			rows := identityWriterRows(t, s.db)
			require.Contains(t, rows, gone)
			if state == "absent" {
				require.Equal(t, 1, result.Orphans)
				require.NotContains(t, rows, rid)
				require.NotContains(t, rows, rvo)
			} else {
				require.Equal(t, 1, result.PendingResolved)
				require.NotContains(t, rows, identityPendingPrefix+keySuffix(op))
				if state == "unreadable" {
					require.Equal(t, 1, result.Unresolved)
					require.Contains(t, rows, identityUnresolvedPrefix+keySuffix(op))
				}
			}
		})
	}
}

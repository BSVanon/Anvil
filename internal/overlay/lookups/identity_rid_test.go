package lookups

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func insertIdentityRIDOutput(t *testing.T, s *IdentityLookupService, tx *transaction.Transaction) (*engine.OutputAdmittedByTopic, *transaction.Outpoint) {
	t.Helper()
	event, op := identityEventPayload(t, tx)
	beef, _ := writerBEEF(t, tx)
	require.NoError(t, s.writer.store.InsertOutputs(t.Context(), writerIdentityTopic, &op.Txid, []uint32{0}, nil, beef, nil))
	return event, op
}

func spendIdentityRIDOutput(t *testing.T, s *IdentityLookupService, op *transaction.Outpoint, spend byte) {
	t.Helper()
	require.NoError(t, s.writer.store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{op}, writerIdentityTopic, &chainhash.Hash{spend}))
}

func identityRIDCopy(t *testing.T, tx *transaction.Transaction) *transaction.Transaction {
	t.Helper()
	out := *tx.Outputs[0]
	out.Satoshis++
	return overlaytest.SpendingTx(t, &out)
}

func flipIdentityRIDBit(t *testing.T, id string) string {
	t.Helper()
	for i := range id {
		flipped := id[i] ^ 1
		if isIdentityHex(string(flipped), 1) {
			return id[:i] + string(flipped) + id[i+1:]
		}
	}
	t.Fatal("fixture rid has no digit that stays hexadecimal after a low-bit flip")
	return ""
}

func TestIdentityRIDAdmission(t *testing.T) {
	for _, tc := range []struct {
		name string
		// The outpoint tombstone wins even if both tombstones are present.
		outpointGone bool
		otherCert    bool
		mismatch     bool
	}{
		{name: "intact"},
		{name: "flipped_bit", mismatch: true},
		{name: "malformed", mismatch: true},
		{name: "missing", mismatch: true},
		{name: "v1_item_only", mismatch: true},
		{name: "outpoint_tombstone", outpointGone: true},
		{name: "unrelated_tombstone", otherCert: true, mismatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newReadyIdentityLookup(t)
			tx, rec := writerCertificate(t, identityHandleType, 71)
			firstEvent, first := insertIdentityRIDOutput(t, s, tx)
			require.NoError(t, s.OutputAdmittedByTopic(t.Context(), firstEvent))
			firstRID, _, gone := writerEvidenceKeys(t, s.writer, first)
			id := identityWriterRows(t, s.db)[firstRID]

			laterTx := identityRIDCopy(t, tx)
			if tc.otherCert {
				laterTx, _ = writerCertificate(t, identityHandleType, 72)
			}
			checked, verdict := topics.CheckIdentityOutput(t.Context(), laterTx, 0)
			require.Equal(t, topics.Admit, verdict.Kind)
			require.Equal(t, rec.IdentityKey, checked.Subject)
			laterEvent, later := insertIdentityRIDOutput(t, s, laterTx)
			suffix := keySuffix(later)
			laterRID, laterRVO, _ := writerEvidenceKeys(t, s.writer, later)
			laterID := identityWriterRows(t, s.db)[laterRID]
			require.NotEqual(t, first, later)
			require.Equal(t, !tc.otherCert, id == laterID)

			spendIdentityRIDOutput(t, s, first, 7)
			require.Contains(t, identityWriterRows(t, s.db), gone)
			require.NoError(t, s.OutputSpent(t.Context(), &engine.OutputSpent{Topic: writerIdentityTopic, Outpoint: first}))

			switch tc.name {
			case "flipped_bit":
				putIdentityEventRow(t, s.db, laterRID, []byte(flipIdentityRIDBit(t, id)))
			case "malformed":
				putIdentityEventRow(t, s.db, laterRID, []byte("bad"))
			case "missing", "v1_item_only":
				require.NoError(t, s.db.Delete([]byte(laterRID), nil))
				if tc.name == "v1_item_only" {
					require.NoError(t, s.db.Delete([]byte(laterRVO), nil))
					body, err := json.Marshal(identityRecord{IdentityKey: rec.IdentityKey, CertifierKey: rec.CertifierKey, AdmittedAt: 8})
					require.NoError(t, err)
					putIdentityEventRow(t, s.db, identityItemPrefix+suffix, body)
				}
			case "outpoint_tombstone":
				putIdentityEventRow(t, s.db, identityTombstonePrefix+suffix, []byte(`{"at":1}`))
			case "unrelated_tombstone":
				putIdentityEventRow(t, s.db, laterRID, []byte(id))
			}

			before := identityDBRows(t, s.db, nil)
			wantMismatch := identityRIDMismatch.Load()
			if tc.mismatch {
				wantMismatch++
			}
			require.NoError(t, s.OutputAdmittedByTopic(t.Context(), laterEvent))
			require.Equal(t, wantMismatch, identityRIDMismatch.Load())
			rows := identityDBRows(t, s.db, nil)
			query, err := json.Marshal(topics.IdentityLookupQuery{IdentityKey: rec.IdentityKey})
			require.NoError(t, err)
			answer, err := s.selectIdentity(t.Context(), &lookup.LookupQuestion{Service: topics.IdentityLookupServiceName, Query: query})
			require.NoError(t, err)
			if tc.otherCert {
				require.Contains(t, rows, identityItemPrefix+suffix)
				require.NotContains(t, rows, identityWithheldPrefix+suffix)
				require.Empty(t, answer.Formulas, "the live primary's evidence pair is broken")
				require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
				answer, err = s.selectIdentity(t.Context(), &lookup.LookupQuestion{Service: topics.IdentityLookupServiceName, Query: query})
				require.NoError(t, err)
				require.Len(t, answer.Formulas, 1)
				return
			}

			code := identityRevelationRevoked
			if tc.outpointGone {
				code = identityReplayedAfterSpend
			}
			require.Equal(t, `{"code":"`+string(code)+`"}`, rows[identityWithheldPrefix+suffix])
			require.Empty(t, answer.Formulas)
			delete(before, identityItemPrefix+suffix) // The v1 item is removed too.
			before[identityWithheldPrefix+suffix] = rows[identityWithheldPrefix+suffix]
			require.Equal(t, before, rows)
		})
	}
}

func TestIdentityRIDAdmissionWithoutDerivedID(t *testing.T) {
	s := newIdentityLookup(t)
	tx, _ := writerCertificate(t, identityHandleType, 73)
	_, op := insertIdentityRIDOutput(t, s, tx)
	checked, verdict := topics.CheckIdentityOutput(t.Context(), tx, op.Index)
	require.Equal(t, topics.Admit, verdict.Kind)

	// Exercise the writer boundary when checking succeeds but derivation fails.
	before := identityDBRows(t, s.db, nil)
	refused := identityIndexRefused.Load()
	w := s.writer
	require.NoError(t, w.applyEvent(func(rev storage.TopicRevision) error {
		return w.admit(t.Context(), op, checked, verdict, "", rev)
	}))
	before[identityWithheldPrefix+keySuffix(op)] = `{"code":"refused"}`
	before[identityNotCurrentPrefix+keySuffix(op)] = ""
	require.Equal(t, before, identityDBRows(t, s.db, nil))
	require.Equal(t, refused+1, identityIndexRefused.Load())
}

func TestIdentityRIDEviction(t *testing.T) {
	for _, state := range []string{"spent", "absent"} {
		t.Run(state, func(t *testing.T) {
			s := newIdentityLookup(t)
			tx, _ := writerCertificate(t, identityHandleType, 74)
			event, op := insertIdentityRIDOutput(t, s, tx)
			require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
			_, other := insertIdentityRIDOutput(t, s, identityRIDCopy(t, tx))
			rid, rvo, _ := writerEvidenceKeys(t, s.writer, op)
			_, otherRVO, _ := writerEvidenceKeys(t, s.writer, other)
			rvoRange := util.BytesPrefix([]byte(identityRVOPrefix))
			require.Equal(t, map[string]string{rvo: "", otherRVO: ""}, identityDBRows(t, s.db, rvoRange))
			if state == "spent" {
				spendIdentityRIDOutput(t, s, op, 8)
			} else {
				require.NoError(t, s.writer.store.DeleteOutput(t.Context(), op, writerIdentityTopic))
			}
			id := identityWriterRows(t, s.db)[rid]
			putIdentityEventRow(t, s.db, rid, []byte(flipIdentityRIDBit(t, id)))

			mismatches := identityRIDMismatch.Load()
			require.NoError(t, s.OutputEvicted(t.Context(), op))
			require.Equal(t, mismatches+1, identityRIDMismatch.Load())
			rows := identityWriterRows(t, s.db)
			require.NotContains(t, rows, rid)
			require.NotContains(t, rows, identityItemPrefix+keySuffix(op))
			require.Equal(t, map[string]string{otherRVO: ""}, identityDBRows(t, s.db, rvoRange))
			_, tombstone := rows[identityTombstonePrefix+keySuffix(op)]
			require.Equal(t, state == "spent", tombstone)
		})
	}
}

func TestIdentityRIDSpend(t *testing.T) {
	for _, name := range []string{"flipped_bit", "intact"} {
		t.Run(name, func(t *testing.T) {
			s := newIdentityLookup(t)
			tx, _ := writerCertificate(t, identityHandleType, 75)
			event, op := insertIdentityRIDOutput(t, s, tx)
			require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
			_, sibling := insertIdentityRIDOutput(t, s, identityRIDCopy(t, tx))
			rid, rvo, gone := writerEvidenceKeys(t, s.writer, op)
			wrongID := flipIdentityRIDBit(t, strings.TrimPrefix(gone, identityGonePrefix))
			if name == "flipped_bit" {
				putIdentityEventRow(t, s.db, rid, []byte(wrongID))
				// A reverse row for this ID at another outpoint cannot confirm it here.
				putIdentityEventRow(t, s.db, identityRVOPrefix+wrongID+":"+keySuffix(sibling), nil)
			}
			mismatches := identityRIDMismatch.Load()
			spendIdentityRIDOutput(t, s, op, 9)
			rows := identityWriterRows(t, s.db)
			require.Contains(t, rows, rvo)
			require.NotContains(t, rows, identityGonePrefix+wrongID)
			pending := identityPendingPrefix + keySuffix(op)
			if name == "flipped_bit" {
				require.Equal(t, mismatches+1, identityRIDMismatch.Load())
				require.Contains(t, rows, pending)
				require.NotContains(t, rows, gone)
				return
			}
			require.NotContains(t, rows, pending)
			require.Contains(t, rows, gone)
			spendIdentityRIDOutput(t, s, sibling, 10)
			require.Equal(t, rows[gone], identityWriterRows(t, s.db)[gone])
			require.Equal(t, mismatches, identityRIDMismatch.Load())
		})
	}
}

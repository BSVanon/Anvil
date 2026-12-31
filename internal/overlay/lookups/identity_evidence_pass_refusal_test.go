package lookups

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestIdentityEvidencePassUnconfirmedRefusal(t *testing.T) {
	for _, mode := range []string{"malformed", "flipped", "other_id"} {
		for _, scenario := range []string{"direct", "strays", "restart"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				s, want, gone := seedUnconfirmedRefusal(t, mode, scenario != "direct")
				mismatches := identityRIDMismatch.Load()
				db := writerFaultDB(s.writer)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if scenario == "restart" {
					// Refusal and cleanup must share one batch. Stop at its
					// write boundary, then compare before and after restart.
					db.afterWrite = func() error {
						cancel()
						return nil
					}
				}
				result, err := s.runEvidencePass(ctx)
				if scenario == "restart" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.NoError(t, err)
				}
				rows := identityDBRows(t, s.db, nil)
				require.NotContains(t, rows, gone, "a refused outpoint cannot revoke the admitted sibling")
				require.Equal(t, want, rows)
				require.Equal(t, 1, result.NotIdentity)
				require.Equal(t, 1, result.PendingResolved)
				require.Zero(t, result.Repaired)
				require.Equal(t, mismatches, identityRIDMismatch.Load())
				require.Equal(t, 1, db.writes)

				if scenario == "restart" {
					for range 2 {
						_, err := s.runEvidencePass(t.Context())
						require.NoError(t, err)
						require.Equal(t, want, identityDBRows(t, s.db, nil))
						require.Equal(t, 1, db.writes)
					}
				}
			})
		}
	}
}

func seedUnconfirmedRefusal(t *testing.T, mode string, withStrays bool) (*IdentityLookupService, map[string]string, string) {
	t.Helper()
	s := newIdentityLookup(t)
	tx, _ := writerCertificate(t, identityHandleType, 93)
	event, sibling := insertIdentityRIDOutput(t, s, tx)
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), event))
	siblingRID, _, gone := writerEvidenceKeys(t, s.writer, sibling)
	serving := assertIdentityServingSet(t, s.writer, sibling)
	require.NotEmpty(t, serving.Keys)
	other, _ := writerCertificate(t, identityHandleType, 94)
	otherEvent, otherOp := insertIdentityRIDOutput(t, s, other)
	require.NoError(t, s.OutputAdmittedByTopic(t.Context(), otherEvent))
	otherRID, _, _ := writerEvidenceKeys(t, s.writer, otherOp)
	rows := identityWriterRows(t, s.db)
	require.Contains(t, rows, identityItemPrefix+keySuffix(sibling))
	id, otherID := rows[siblingRID], rows[otherRID]
	require.NotEqual(t, id, otherID)

	nine := make([]*transaction.TransactionOutput, 9)
	for i := range nine {
		nine[i] = tx.Outputs[0]
	}
	op := seedPassLegacy(t, s, overlaytest.SpendingTx(t, nine...), false)
	suffix := keySuffix(op)
	rid, pending := identityRIDPrefix+suffix, identityPendingPrefix+suffix
	wrong := map[string]string{"malformed": "bad", "flipped": flipIdentityRIDBit(t, id), "other_id": otherID}[mode]
	putIdentityEventRow(t, s.db, rid, []byte(wrong))
	spendIdentityRIDOutput(t, s, op, 7)
	var strays []string
	if withStrays {
		strays = []string{identityRVOKey(id, suffix), identityRVOKey(flipIdentityRIDBit(t, otherID), suffix)}
		for _, stray := range strays {
			require.NotEqual(t, identityRVOKey(wrong, suffix), stray)
			putIdentityEventRow(t, s.db, stray, nil)
		}
	}
	want := identityDBRows(t, s.db, nil)
	require.Contains(t, want, pending)
	require.NotContains(t, want, gone)
	delete(want, rid)
	delete(want, pending)
	for _, stray := range strays {
		delete(want, stray)
	}
	want[identityWithheldPrefix+suffix] = `{"code":"not_identity"}`
	return s, want, gone
}

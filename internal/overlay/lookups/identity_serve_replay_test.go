package lookups

import (
	"context"
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestIdentityServeSpendBeforeAdmissionOrBoot(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			f := NewIdentityServeFixture(t)
			src, _, _ := IdentityServeCertificate(t, 19)
			copy := f.Admit(t, IdentityServeCopy(t, src, 2), false)
			question := &lookup.LookupQuestion{Service: topics.IdentityLookupServiceName,
				Query: fmt.Appendf(nil, `{"outpoint":%q}`, copy.String())}
			assertHidden := func() {
				t.Helper()
				answer, err := f.Service.selectIdentity(t.Context(), question)
				require.NoError(t, err)
				require.Empty(t, answer.Formulas)
			}

			if legacy {
				seedPassLegacy(t, f.Service, src, true)
				answer, err := f.Service.selectIdentity(t.Context(), question)
				require.ErrorIs(t, err, sidecar.ErrLookupUnavailable)
				require.Nil(t, answer)
			} else {
				require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
				answer, err := f.Service.selectIdentity(t.Context(), question)
				require.NoError(t, err)
				require.Len(t, answer.Formulas, 1)
				event, held := identityEventPayload(t, src)
				store := identitySpendEngineStore{Storage: f.Store, afterInsert: func(ctx context.Context, id *chainhash.Hash) error {
					require.Equal(t, held.Txid, *id)
					require.NoError(t, f.Store.MarkUTXOsAsSpent(ctx, []*transaction.Outpoint{held}, writerIdentityTopic, &chainhash.Hash{7}))
					assertHidden()
					return errIdentityWriterTestIO
				}}
				eng, _ := identitySpendEngine(t, f.Service, store, held)
				_, err = eng.Submit(t.Context(), overlay.TaggedBEEF{Beef: event.AtomicBEEF, Topics: []string{writerIdentityTopic}}, engine.SubmitModeHistorical, nil)
				require.ErrorIs(t, err, errIdentityWriterTestIO)
				_, err = f.DB.Get([]byte(identityItemPrefix+keySuffix(held)), nil)
				require.Error(t, err, "the held admission never reached its identity callback")
				assertHidden()
			}
			require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
			assertHidden()
		})
	}
}

func TestIdentityServeSweepLoneMarkedItems(t *testing.T) {
	for _, prefix := range []string{identityWithheldPrefix, identityTombstonePrefix} {
		t.Run(prefix, func(t *testing.T) {
			f := NewIdentityServeFixture(t)
			s := f.Service
			tx, subject, certifier := IdentityServeCertificate(t, 20)
			marked := f.Admit(t, tx, false)
			tx, _, _ = IdentityServeCertificate(t, 21)
			control := f.Admit(t, tx, false)
			require.NoError(t, s.RunIdentityEvidencePass(t.Context()))

			// Model an item-only legacy reinsert without the v2 serving set.
			require.NoError(t, s.OutputNoLongerRetainedInHistory(t.Context(), marked, writerIdentityTopic))
			f.LegacyRows(t, marked, subject, certifier, false)
			mark := prefix + keySuffix(marked)
			putIdentityEventRow(t, f.DB, mark, []byte("malformed mark"))
			if prefix == identityWithheldPrefix {
				require.NoError(t, f.DB.Delete([]byte(identityTombstonePrefix+keySuffix(marked)), nil))
			}
			before := identityDBRows(t, f.DB, nil)
			require.Contains(t, before, identityItemPrefix+keySuffix(control))
			db := writerFaultDB(s.writer)

			s.RunIdentitySweeps(t.Context())
			require.Equal(t, 1, db.writes)
			delete(before, identityItemPrefix+keySuffix(marked))
			require.Equal(t, before, identityDBRows(t, f.DB, nil))
			s.RunIdentitySweeps(t.Context())
			require.Equal(t, 1, db.writes)
		})
	}
}

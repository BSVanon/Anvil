package lookups

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestReviewDirtyIDWithExtraRVO(t *testing.T) {
	for _, test := range []struct {
		name string
		rank int
		boot bool
	}{{"worker", 89, false}, {"boot", 89, true}, {"spend", 15, false}} {
		t.Run(test.name, func(t *testing.T) {
			s := newIdentityLookup(t)
			if !test.boot {
				require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
			}
			points, id, unrelated := seedStrayIdentityRVO(t, s, test.rank)
			stray := identityRVOKey(id, keySuffix(unrelated))
			assertServing := func() {
				t.Helper()
				_, err := s.db.Get([]byte(identityWithheldPrefix+keySuffix(unrelated)), nil)
				require.ErrorIs(t, err, leveldb.ErrNotFound, "unrelated output was withheld")
				_, err = s.db.Get([]byte(stray), nil)
				require.NoError(t, err, "stray row was removed")
				query := &lookup.LookupQuestion{Service: topics.IdentityLookupServiceName,
					Query: fmt.Appendf(nil, `{"outpoint":%q}`, unrelated.String())}
				answer, err := s.selectIdentity(t.Context(), query)
				require.NoError(t, err)
				require.Len(t, answer.Formulas, 1)
				require.Equal(t, unrelated, answer.Formulas[0].Outpoint)
			}
			wantStray := 1
			if test.boot {
				body, err := identityRevelationTombstone(points[0], 1)
				require.NoError(t, err)
				putIdentityEventRow(t, s.db, identityGonePrefix+id, body)
				require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
				assertServing()
				assertIdentityCleanupSiblings(t, s, points, id)
				require.Equal(t, 200, s.IdentityEvidenceStatus().SiblingsWithheld)
			} else {
				spendIdentityCleanupSource(t, s, points[0])
				assertServing()
				if test.rank < identitySpendSiblingLimit {
					require.EqualValues(t, 1, s.IdentityEvidenceStatus().StrayRVO)
					wantStray++ // The worker also encounters the retained row.
				}
				require.Contains(t, identityWriterRows(t, s.db), identityDirtyPrefix+id)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				scanned := make(chan struct{}, 2)
				s.cleanup.afterScan = func() { scanned <- struct{}{} }
				done := s.StartIdentityCleanup(ctx)
				defer func() { cancel(); <-done }()
				waitIdentityCleanup(t, ctx, scanned)
				assertServing()
				assertIdentityCleanupSiblings(t, s, points[1:], id)
				require.EqualValues(t, 135, s.IdentityEvidenceStatus().CleanupSiblingsWithheld)
			}
			require.EqualValues(t, wantStray, s.IdentityEvidenceStatus().StrayRVO)
		})
	}
}

func seedStrayIdentityRVO(t *testing.T, s *IdentityLookupService, rank int) ([]*transaction.Outpoint, string, *transaction.Outpoint) {
	t.Helper()
	tx, rec := writerCertificate(t, identityHandleType, 95)
	out := *tx.Outputs[0]
	for amount := uint64(1); amount <= overlaytest.FundingSatoshis; amount++ {
		out.Satoshis = amount
		candidate := overlaytest.SpendingTx(t, &out)
		op := &transaction.Outpoint{Txid: *candidate.TxID()}
		suffix := keySuffix(op)
		// Reserve room on both sides so placement has no narrow hash gap.
		if suffix[0] < '4' || suffix[0] > 'b' {
			continue
		}
		beef, _ := writerBEEF(t, candidate)
		require.NoError(t, s.writer.store.InsertOutputs(t.Context(), writerIdentityTopic, candidate.TxID(), []uint32{0}, nil, beef, nil))
		require.NoError(t, s.writer.write(op, rec, writerRevision(t, s.writer), false))
		points, id := seedIdentityCleanupAtRank(t, s, suffix, rank)
		_, _, gone := writerEvidenceKeys(t, s.writer, op)
		require.NotEqual(t, identityGonePrefix+id, gone)
		putIdentityEventRow(t, s.db, identityRVOKey(id, suffix), nil)
		return points, id, op
	}
	t.Fatal("no unrelated outpoint in the middle of the key range")
	return nil, "", nil
}

func TestIdentityCleanupFinalWalkAllowsAdmission(t *testing.T) {
	s := newIdentityLookup(t)
	points, id := seedIdentityCleanup(t, s)
	spendIdentityCleanupSource(t, s, points[0])
	tx, _ := writerCertificate(t, identityHandleType, 95)
	event, op := identityEventPayload(t, tx)
	eng, spend := identitySpendEngine(t, s, s.writer.store, op)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	entered, release, scanned := make(chan struct{}), make(chan struct{}), make(chan struct{}, 2)
	unblock := sync.OnceFunc(func() { close(release) })
	checks := 0
	s.writer.beforeCleanupVerify = func() {
		checks++
		if checks == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	s.cleanup.afterScan = func() { scanned <- struct{}{} }
	done := s.StartIdentityCleanup(ctx)
	defer func() { unblock(); cancel(); <-done }()
	waitIdentityCleanup(t, ctx, entered)

	admitted := make(chan error, 1)
	go func() {
		_, err := eng.Submit(ctx, overlay.TaggedBEEF{Beef: event.AtomicBEEF, Topics: spend.Topics}, engine.SubmitModeHistorical, nil)
		admitted <- err
	}()
	admitCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	select {
	case err := <-admitted:
		require.NoError(t, err)
	case <-admitCtx.Done():
		unblock()
		<-admitted
		t.Fatal("engine admission could not complete during the final walk")
	}
	require.NotEmpty(t, assertIdentityServingSet(t, s.writer, op).Keys)
	require.Contains(t, identityWriterRows(t, s.db), identityDirtyPrefix+id)
	unblock()
	waitIdentityCleanup(t, ctx, scanned)
	require.Equal(t, 2, checks, "the unrelated admission invalidates the first revision")
	assertIdentityCleanupSiblings(t, s, points[1:], id)
}

func TestIdentityEvidencePassRestoredRowsWithoutItem(t *testing.T) {
	s := newIdentityLookup(t)
	tx, rec := writerCertificate(t, identityHandleType, 96)
	_, op := insertIdentityRIDOutput(t, s, tx)
	rid, rvo, rgone := writerEvidenceKeys(t, s.writer, op)
	body, err := identityRevelationTombstone(op, 1)
	require.NoError(t, err)
	putIdentityEventRow(t, s.db, rgone, body)
	require.NoError(t, s.writer.withhold(op, identityRevelationRevoked, false, writerRevision(t, s.writer)))
	v1 := string(identityHashKey(identityKeyIndexPrefix, rec.IdentityKey, &op.Txid, op.Index))
	v2 := identitySideKey("handle", keySuffix(op))
	putIdentityEventRow(t, s.db, v1, nil)
	putIdentityEventRow(t, s.db, v2, nil)
	before := identityWriterRows(t, s.db)
	delete(before, v1)
	delete(before, v2)
	fault := writerFaultDB(s.writer)
	require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
	require.Equal(t, before, identityWriterRows(t, s.db))
	require.Contains(t, before, rid)
	require.Contains(t, before, rvo)
	require.Equal(t, 1, fault.writes)
	require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
	require.Equal(t, 1, fault.writes)
}

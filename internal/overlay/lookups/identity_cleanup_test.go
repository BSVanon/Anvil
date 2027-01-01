package lookups

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func seedIdentityCleanup(t *testing.T, s *IdentityLookupService) ([]*transaction.Outpoint, string) {
	t.Helper()
	return seedIdentityCleanupAtRank(t, s, "", 0)
}

func seedIdentityCleanupAtRank(t *testing.T, s *IdentityLookupService, pivot string, rank int) ([]*transaction.Outpoint, string) {
	t.Helper()
	tx, rec := writerCertificate(t, identityHandleType, 94)
	points := make([]*transaction.Outpoint, 0, 200)
	for amount := uint64(1); len(points) < cap(points) && amount <= overlaytest.FundingSatoshis; amount++ {
		out := *tx.Outputs[0]
		out.Satoshis = amount
		copyTx := overlaytest.SpendingTx(t, &out)
		op := &transaction.Outpoint{Txid: *copyTx.TxID()}
		// The first copy is spent. Only the other 199 determine the rank.
		beforePivot := len(points) > 0 && len(points) <= rank
		if pivot != "" && (keySuffix(op) < pivot) != beforePivot {
			continue
		}
		beef, _ := writerBEEF(t, copyTx)
		require.NoError(t, s.writer.store.InsertOutputs(t.Context(), writerIdentityTopic, copyTx.TxID(), []uint32{0}, nil, beef, nil))
		require.NoError(t, s.writer.write(op, rec, writerRevision(t, s.writer), false))
		points = append(points, op)
	}
	require.Len(t, points, cap(points))
	_, _, gone := writerEvidenceKeys(t, s.writer, points[0])
	return points, strings.TrimPrefix(gone, identityGonePrefix)
}

func spendIdentityCleanupSource(t *testing.T, s *IdentityLookupService, op *transaction.Outpoint) {
	t.Helper()
	eng, spend := identitySpendEngine(t, s, s.writer.store, op)
	_, err := eng.Submit(t.Context(), spend, engine.SubmitModeHistorical, nil)
	require.NoError(t, err)
}

func waitIdentityCleanup(t *testing.T, ctx context.Context, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func assertIdentityCleanupSiblings(t *testing.T, s *IdentityLookupService, points []*transaction.Outpoint, id string) {
	t.Helper()
	rows := identityWriterRows(t, s.db)
	require.NotContains(t, rows, identityDirtyPrefix+id)
	for _, op := range points {
		suffix := keySuffix(op)
		require.JSONEq(t, `{"code":"revelation_revoked"}`, rows[identityWithheldPrefix+suffix])
		require.NotContains(t, rows, identityReversePrefix+suffix)
		for key := range rows {
			require.False(t, isIdentityServingKey(key, suffix), key)
		}
	}
}

func TestIdentityCleanupAfterSpend(t *testing.T) {
	s := newIdentityLookup(t)
	points, id := seedIdentityCleanup(t, s)
	dirty := []byte(identityDirtyPrefix + id)
	fault := writerFaultDB(s.writer)
	var first map[string]string
	scanned := make(chan struct{}, 1)
	s.cleanup.afterScan = func() { scanned <- struct{}{} }
	fault.afterWrite = func() error {
		has, err := s.db.Has(dirty, nil)
		if err != nil {
			return err
		}
		if has && first == nil {
			first = identityWriterRows(t, s.db)
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	done := s.StartIdentityCleanup(ctx)
	defer func() { cancel(); <-done }()
	require.Equal(t, done, s.StartIdentityCleanup(ctx), "one worker per service")
	waitIdentityCleanup(t, ctx, scanned) // Startup scan.
	spendIdentityCleanupSource(t, s, points[0])
	waitIdentityCleanup(t, ctx, scanned) // Spend signal.
	require.Contains(t, first, string(dirty))
	var spentWithholds int
	for key := range first {
		if strings.HasPrefix(key, identityWithheldPrefix) {
			spentWithholds++
		}
	}
	require.Equal(t, 64, spentWithholds)
	require.EqualValues(t, 135, s.IdentityEvidenceStatus().CleanupSiblingsWithheld)
	require.EqualValues(t, 1, s.IdentityEvidenceStatus().CleanupIDsCleaned)
	assertIdentityCleanupSiblings(t, s, points[1:], id)

	writes := fault.writes
	s.writer.signalIdentityCleanup()
	waitIdentityCleanup(t, ctx, scanned) // Second signal, handled by the live worker.
	require.Equal(t, writes, fault.writes, "re-running a signaled cleanup is read-only")
}

func TestIdentityCleanupBatchRestart(t *testing.T) {
	s := newIdentityLookup(t)
	points, id := seedIdentityCleanup(t, s)
	spendIdentityCleanupSource(t, s, points[0])
	seed := identityDBRows(t, s.db, nil)
	var want map[string]string
	// The spent outpoint has no rvo. The worker visits 199 rows in
	// three full pages and one short page, including the already withheld rows.
	for _, boundary := range []int{-1, 0, 1, 2, 3, 4} {
		t.Run(fmt.Sprint(boundary), func(t *testing.T) {
			s := newIdentityLookup(t)
			batch := new(leveldb.Batch)
			for key, value := range seed {
				batch.Put([]byte(key), []byte(value))
			}
			require.NoError(t, s.db.Write(batch, nil))
			fault := writerFaultDB(s.writer)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			scanned := make(chan struct{}, 1)
			s.cleanup.afterScan = func() { scanned <- struct{}{} }
			page := 0
			s.cleanup.atPageBoundary = func() {
				if page == boundary {
					cancel()
				}
				page++
			}
			done := s.StartIdentityCleanup(ctx)
			defer func() { cancel(); <-done }()
			if boundary < 0 {
				waitIdentityCleanup(t, ctx, scanned)
				cancel()
			}
			<-done
			if boundary >= 0 {
				<-scanned
				require.Equal(t, boundary+1, page)
				require.Contains(t, identityWriterRows(t, s.db), identityDirtyPrefix+id)
				restarted, err := NewIdentityLookupService(storage.New(s.db), s.db)
				require.NoError(t, err)
				ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
				restarted.cleanup.afterScan = func() { scanned <- struct{}{} }
				restartedDone := restarted.StartIdentityCleanup(ctx)
				defer func() { stop(); <-restartedDone }()
				waitIdentityCleanup(t, ctx, scanned)
				stop()
				<-restartedDone
			}
			assertIdentityCleanupSiblings(t, s, points[1:], id)
			rows := identityWriterRows(t, s.db)
			if boundary < 0 {
				want = rows
			} else {
				require.Equal(t, want, rows)
			}
			writes := fault.writes
			require.False(t, s.scanDirtyIdentities(t.Context(), nil))
			require.Equal(t, writes, fault.writes)
		})
	}
}

func TestIdentityCleanupDirtyWithoutRevocation(t *testing.T) {
	s := newIdentityLookup(t)
	op := admitWriterOutput(t, s.writer, 95)
	_, _, gone := writerEvidenceKeys(t, s.writer, op)
	dirty := identityDirtyPrefix + strings.TrimPrefix(gone, identityGonePrefix)
	require.NoError(t, s.writer.write(op, identityRecordFixture(), writerRevision(t, s.writer), false))
	putIdentityEventRow(t, s.db, dirty, nil)
	fault := writerFaultDB(s.writer)
	before := identityWriterRows(t, s.db)
	require.False(t, s.scanDirtyIdentities(t.Context(), nil), "a bug state must not spin")
	require.Equal(t, 0, fault.writes)
	require.Equal(t, before, identityWriterRows(t, s.db))
	require.EqualValues(t, 1, s.IdentityEvidenceStatus().CleanupMissingRevocation)
}

func TestIdentityCleanupConcurrentEngine(t *testing.T) {
	s := newIdentityLookup(t)
	points, id := seedIdentityCleanup(t, s)
	spendIdentityCleanupSource(t, s, points[0])

	type submission struct {
		eng          *engine.Engine
		admit, spend overlay.TaggedBEEF
		op           *transaction.Outpoint
	}
	fault := writerFaultDB(s.writer)
	work := make([]submission, 101)
	for i := range work {
		tx, _ := writerCertificate(t, identityHandleType, byte(i+100))
		event, op := identityEventPayload(t, tx)
		eng, spend := identitySpendEngine(t, s, s.writer.store, op)
		work[i] = submission{eng, overlay.TaggedBEEF{Beef: event.AtomicBEEF, Topics: spend.Topics}, spend, op}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	entered, active, cleaned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	begin := sync.OnceFunc(func() { close(entered) })
	end := sync.OnceFunc(func() { close(cleaned) })
	fault.afterWrite = func() error {
		begin()
		select {
		case <-active:
		case <-ctx.Done():
			return ctx.Err()
		}
		has, err := s.db.Has([]byte(identityDirtyPrefix+id), nil)
		if err == nil && !has {
			end()
		}
		return err
	}
	worker := s.StartIdentityCleanup(ctx)
	defer func() { cancel(); <-worker }()
	waitIdentityCleanup(t, ctx, entered)
	engineDone := make(chan error, 1)
	engineExited := make(chan struct{})
	defer func() { cancel(); <-engineExited }()
	go func() {
		defer close(engineExited)
		close(active)
		for i, job := range work {
			if _, err := job.eng.Submit(ctx, job.admit, engine.SubmitModeHistorical, nil); err != nil {
				engineDone <- err
				return
			}
			if i == len(work)-1 {
				break // Keep a live serving control alongside the 100 spends.
			}
			if _, err := job.eng.Submit(ctx, job.spend, engine.SubmitModeHistorical, nil); err != nil {
				engineDone <- err
				return
			}
		}
		engineDone <- nil
	}()
	select {
	case err := <-engineDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waitIdentityCleanup(t, ctx, cleaned)
	assertIdentityCleanupSiblings(t, s, points[1:], id)
	rows := identityWriterRows(t, s.db)
	live := work[len(work)-1].op
	require.NotContains(t, rows, identityWithheldPrefix+keySuffix(live))
	require.NotEmpty(t, assertIdentityServingSet(t, s.writer, live).Keys)
	for _, job := range work[:len(work)-1] {
		suffix := keySuffix(job.op)
		require.NotContains(t, rows, identityWithheldPrefix+suffix)
		require.Contains(t, rows, identityTombstonePrefix+suffix)
		require.NotContains(t, rows, identityReversePrefix+suffix)
		for key := range rows {
			require.False(t, isIdentityServingKey(key, suffix), key)
		}
	}
}

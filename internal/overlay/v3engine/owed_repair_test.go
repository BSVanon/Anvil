package v3engine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/comparer"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func TestOwedRepairResolvesUnrecoverableAbandonment(t *testing.T) {
	for _, test := range []struct {
		name, service, errorClass string
		removeBEEF                bool
	}{
		{"unregistered", "ls_unregistered", "abandoned_lookup_unregistered", false},
		{"missing-beef", commitDeclaredService, abandonMissingBEEF, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			fixture := newStallingEngineQuota(t, nil, 0, func(cfg *Config) {
				cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			})
			tx, point, pair := seedAbandonedDeclared(t, fixture, test.service)
			completion := completionFor(fixture.eng)
			require.NoError(t, completion.CompleteOwed(t.Context(), fixture.eng, pair, false))
			if test.removeBEEF {
				require.NoError(t, fixture.storageDB.Delete(storedBEEFKey(tx), nil))
			}
			logs.Reset()
			require.NoError(t, RepairOverlayCompletion(t.Context(), fixture.eng))
			entries, err := fixture.store.Abandonments()
			require.NoError(t, err)
			require.Empty(t, entries)
			lifetime, err := fixture.store.AbandonmentCount(pair.Topic)
			require.NoError(t, err)
			require.Equal(t, 1, lifetime)
			require.Contains(t, logs.String(), "overlay completion abandonment unrecoverable")
			require.Contains(t, logs.String(), "error_class="+test.errorClass)
			for _, detail := range []string{pair.Topic, point.Txid.String(), test.service} {
				require.NotContains(t, logs.String(), detail)
			}
		})
	}
}

func TestOwedRepairDeclaredQuota(t *testing.T) {
	fixture := newStallingEngineQuota(t, nil, 1)
	_, _, pair := seedAbandonedDeclared(t, fixture, commitDeclaredService)
	completion := completionFor(fixture.eng)
	service := fixture.declaredService
	entries, err := fixture.store.Abandonments()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.ErrorIs(t, completion.retryAbandonment(t.Context(), entries[0], owedLookups(fixture.eng)), ErrCompletionBusy)
	assertPending(t, service, 1)
	require.Zero(t, service.StoredBytes())

	require.NoError(t, completion.CompleteOwed(t.Context(), fixture.eng, pair, false))
	assertPending(t, service, 0)
	registered, ok := fixture.eng.GetLookupService(commitDeclaredService)
	require.True(t, ok)
	calls := 0
	fixture.eng.RegisterLookupService(commitDeclaredService, repairAdmissionProbe{registered, func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		calls++
		if err := registered.OutputAdmittedByTopic(ctx, event); err != nil {
			return err
		}
		if calls == 1 {
			return errors.New("temporary callback failure after indexing")
		}
		return nil
	}})
	require.NoError(t, RepairOverlayCompletion(t.Context(), fixture.eng))
	used := service.StoredBytes()
	require.Positive(t, used)
	require.ErrorIs(t, service.CheckAdmission(), declaredlookup.ErrQuotaExceeded)
	retry, err := fixture.store.Abandonments()
	require.NoError(t, err)
	require.Equal(t, entries, retry, "the second repair must encounter the same active entry")
	require.NoError(t, RepairOverlayCompletion(t.Context(), fixture.eng))
	require.Equal(t, 2, calls)
	require.Equal(t, used, service.StoredBytes())
	assertPending(t, service, 0)
	dirty, err := service.IsDirty()
	require.NoError(t, err)
	require.False(t, dirty)
	entries, err = fixture.store.Abandonments()
	require.NoError(t, err)
	require.Empty(t, entries)
}

type repairAdmissionProbe struct {
	engine.LookupService
	admit func(context.Context, *engine.OutputAdmittedByTopic) error
}

func (probe repairAdmissionProbe) OutputAdmittedByTopic(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
	return probe.admit(ctx, event)
}

func TestOwedRepairTerminalCompletionFailures(t *testing.T) {
	for _, class := range []string{abandonDeclaredEvent, abandonUnreadableBEEF, "transient"} {
		t.Run(class, func(t *testing.T) {
			var logs lockedBuffer
			fixture := newStallingEngineQuota(t, nil, 0, func(cfg *Config) {
				cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			})
			lock := script.Script{script.OpTRUE}
			if class == abandonDeclaredEvent {
				lock[0] = script.OpFALSE
			}
			tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1})
			beef, err := transaction.NewBeefFromTransaction(tx)
			require.NoError(t, err)
			pair := storage.OwedPair{Topic: commitDeclaredTopic, Txid: *tx.TxID()}
			require.NoError(t, fixture.store.InsertOutputs(t.Context(), pair.Topic, &pair.Txid, []uint32{0}, nil, beef, nil))
			switch class {
			case abandonUnreadableBEEF:
				require.NoError(t, fixture.storageDB.Put(storedBEEFKey(tx), []byte{0xff}, nil))
			case "transient":
				added, err := fixture.store.AbandonLookup(pair, storage.AbandonedLookup{Service: commitDeclaredService, ErrorClass: "fixture"})
				require.NoError(t, err)
				require.True(t, added)
			}
			require.NoError(t, completionFor(fixture.eng).CompleteOwed(t.Context(), fixture.eng, pair, false))
			entries, err := fixture.store.Abandonments()
			require.NoError(t, err)
			require.Len(t, entries, 1)
			calls := 0
			if class == "transient" {
				service, ok := fixture.eng.GetLookupService(commitDeclaredService)
				require.True(t, ok)
				fixture.eng.RegisterLookupService(commitDeclaredService, repairAdmissionProbe{service, func(context.Context, *engine.OutputAdmittedByTopic) error {
					calls++
					return errors.New("temporary lookup failure")
				}})
			} else {
				require.Equal(t, class, entries[0].ErrorClass)
			}
			logStart := len(logs.String())
			for range 2 {
				require.NoError(t, RepairOverlayCompletion(t.Context(), fixture.eng))
			}
			active, err := fixture.store.Abandonments()
			require.NoError(t, err)
			captured := logs.String()[logStart:]
			if class == "transient" {
				require.Equal(t, 2, calls)
				require.Equal(t, entries, active)
				require.NotContains(t, captured, "unrecoverable")
			} else if class == abandonUnreadableBEEF {
				// Revision 3.2 keeps the terminal stored-damage disposition.
				require.Equal(t, entries, active)
				require.Empty(t, captured)
			} else {
				require.Empty(t, active)
				require.Contains(t, captured, "error_class="+class)
				require.NotContains(t, captured, pair.Txid.String())
				require.NotContains(t, captured, pair.Topic)
				require.NotContains(t, captured, commitDeclaredService)
			}
			lifetime, err := fixture.store.AbandonmentCount(pair.Topic)
			require.NoError(t, err)
			require.Equal(t, 1, lifetime)
		})
	}
}

func seedAbandonedDeclared(t *testing.T, fixture *stallingEngine, name string) (*transaction.Transaction, transaction.Outpoint, storage.OwedPair) {
	t.Helper()
	raw := uniqueDeclaredBEEF(t, 1)
	beef, tx, id, err := transaction.ParseBeef(raw)
	require.NoError(t, err)
	point := transaction.Outpoint{Txid: *id}
	pair := storage.OwedPair{Topic: commitDeclaredTopic, Txid: *id}
	token := fixtureIntentToken(1)
	ctx := overlayctx.WithAdmissionBEEFLength(declaredlookup.WithIntentToken(t.Context(), token), len(raw))
	require.NoError(t, fixture.declaredService.PrepareTransitions(id, token, []uint32{0}, nil))
	require.NoError(t, fixture.store.InsertOutputs(ctx, pair.Topic, id, []uint32{0}, nil, beef, nil))
	added, err := fixture.store.AbandonLookup(pair, storage.AbandonedLookup{Service: name, ErrorClass: "fixture"})
	require.NoError(t, err)
	require.True(t, added)
	return tx, point, pair
}

type owedReadComparer struct {
	comparer.Comparer
	beforeOwedRead func()
}

func (c *owedReadComparer) Compare(a, b []byte) int {
	if c.beforeOwedRead != nil && (bytes.HasPrefix(a, []byte("owe:")) || bytes.HasPrefix(b, []byte("owe:"))) {
		hook := c.beforeOwedRead
		c.beforeOwedRead = nil
		hook()
	}
	return c.Comparer.Compare(a, b)
}

func TestOwedEngineChecksAvailabilityInsideGuardedWrite(t *testing.T) {
	fixture := newStallingEngine(t)
	tx, _ := submitQuotaTxs(t)
	require.NoError(t, submitQuotaTx(t, fixture.eng, tx))
	service := fixture.declaredService
	require.Positive(t, service.StoredBytes(), "clear must have a row to visit")
	completion := completionFor(fixture.eng)
	comparator := &owedReadComparer{Comparer: comparer.DefaultComparer}
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "guard"), &opt.Options{Comparer: comparator})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	completion.store = storage.New(db)
	beef, _, id, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 2))
	require.NoError(t, err)
	pair := storage.OwedPair{Topic: commitDeclaredTopic, Txid: *id}
	require.NoError(t, completion.store.InsertOutputs(t.Context(), pair.Topic, id, []uint32{0}, nil, beef, nil))

	failed := false
	comparator.beforeOwedRead = func() {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, service.Reindex(ctx, &declaredlookup.SliceIterator{}), context.Canceled)
		failed = true
	}
	require.Error(t, completion.abandonLookup(pair, &transaction.Outpoint{Txid: *id}, commitDeclaredService, "fixture"))
	require.True(t, failed, "the namespace must fail during the owed read")
	entries, err := completion.store.Abandonments()
	require.NoError(t, err)
	require.Empty(t, entries)
	record, err := completion.store.ReadOwed(pair)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.Empty(t, record.Abandoned)
}

package v3engine

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestReviewReadOnlyCorrection(t *testing.T) {
	for _, action := range []string{"deleted", "spent"} {
		t.Run(action, func(t *testing.T) {
			var cfg *Config
			f := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
			pair := seedOwedDeclaredCoverage(t, f.declaredService, f.store)
			beef, _, err := f.store.CompletionAdmission(&pair.Txid)
			require.NoError(t, err)
			ctx := declaredlookup.WithIntentToken(t.Context(), fixtureIntentToken(1))
			require.NoError(t, f.declaredService.OutputAdmittedByTopic(ctx, &engine.OutputAdmittedByTopic{Topic: pair.Topic, AtomicBEEF: beef}))
			assertPending(t, f.declaredService, 0)
			q := &lookup.LookupQuestion{Service: commitDeclaredService, Query: []byte("{}")}
			rows, _, current, err := f.declaredService.LookupAll(t.Context(), q)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.False(t, current)

			point := &transaction.Outpoint{Txid: pair.Txid}
			if action == "spent" {
				require.False(t, f.declaredService.RetainsSpent())
				_, spender := quotaTestBeef(t, 2)
				require.NoError(t, f.store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{point}, pair.Topic, spender.TxID()))
			} else {
				require.NoError(t, f.store.DeleteOutput(t.Context(), point, pair.Topic))
			}
			require.NoError(t, f.lookupDB.SetReadOnly())
			require.NoError(t, RepairOverlayCompletion(t.Context(), f.eng))
			assertRemovalOwed(t, f.store, pair)
			_, _, current, err = f.declaredService.LookupAll(t.Context(), q)
			require.NoError(t, err)
			assert.False(t, current)

			restoreLookupWrites(t, cfg)
			cfg.Storage = storage.NewForBoot(f.storageDB)
			eng, err := New(cfg)
			require.NoError(t, err)
			require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
			assertRemovalSettled(t, cfg.Storage, pair)
			service := registeredDeclaredService(t, eng)
			rows, total, current, err := service.LookupAll(t.Context(), q)
			require.NoError(t, err)
			assert.Empty(t, rows)
			assert.Zero(t, total)
			assert.True(t, current)
			answer, err := service.Lookup(t.Context(), q)
			require.NoError(t, err)
			assert.Empty(t, answer.Formulas)
			assertPending(t, service, 0)
		})
	}
}

func TestReviewBuiltinReadOnlyCorrection(t *testing.T) {
	var cfg *Config
	f := newStallingEngineQuota(t, nil, 0, func(c *Config) {
		cfg = c
		c.BuiltinTopics = []string{topics.UMPTopicName}
	})
	pair, question := seedOwedUsers(t, f)
	service, ok := f.eng.GetLookupService(question.Service)
	require.True(t, ok)
	beef, _, err := f.store.CompletionAdmission(&pair.Txid)
	require.NoError(t, err)
	require.NoError(t, service.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{Topic: pair.Topic, AtomicBEEF: beef}))
	assertOwedUsersSnapshot(t, f.eng, question, pair, 1, false)
	require.NoError(t, f.store.DeleteOutput(t.Context(), &transaction.Outpoint{Txid: pair.Txid}, pair.Topic))
	require.NoError(t, f.lookupDB.SetReadOnly())
	require.NoError(t, RepairOverlayCompletion(t.Context(), f.eng))
	assertRemovalOwed(t, f.store, pair)

	eng := restartOwedBuiltin(t, f, cfg, []string{})
	require.False(t, eng.HasLookupService(question.Service))
	assertRemovalOwed(t, cfg.Storage, pair)
	RetryOwedDue(t.Context(), eng, time.Now().Add(48*time.Hour))
	require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
	assertRemovalOwed(t, cfg.Storage, pair)
	require.True(t, cfg.Storage.BeginCompletionClaim(commitDeclaredTopic)())

	restoreLookupWrites(t, cfg)
	cfg.BeforeCompletionBoot = func(eng *engine.Engine) {
		assertRemovalOwed(t, cfg.Storage, pair)
		service, ok := eng.GetLookupService(question.Service)
		require.True(t, ok)
		_, _, current, err := service.(lookupguard.CompleteService).LookupAll(t.Context(), question)
		require.NoError(t, err)
		assert.False(t, current)
	}
	eng = restartOwedBuiltin(t, f, cfg, []string{pair.Topic})
	require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
	assertRemovalSettled(t, cfg.Storage, pair)
	assertOwedUsersSnapshot(t, eng, question, pair, 0, true)
}

func TestReviewAdmissionThenCorrection(t *testing.T) {
	t.Run("admission", func(t *testing.T) { testCorrectionAfterDisposition(t, false) })
	t.Run("legacy-correction", func(t *testing.T) { testCorrectionAfterDisposition(t, true) })
}

func testCorrectionAfterDisposition(t *testing.T, correction bool) {
	t.Helper()
	var cfg *Config
	f := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
	pair := seedOwedDeclaredCoverage(t, f.declaredService, f.store)
	point := transaction.Outpoint{Txid: pair.Txid}
	added, err := f.store.AbandonLookup(pair, storage.AbandonedLookup{
		Service: commitDeclaredService, ErrorClass: "fixture", Correction: correction,
	})
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, f.store.DeleteOutput(t.Context(), &point, pair.Topic))
	loaded, refused := declared.LoadDir(f.declaredDir, ReservedTopicNames())
	require.Empty(t, refused)
	require.Len(t, loaded, 1)
	ns := DeclaredNamespace(pair.Topic, loaded[0].Fingerprint)
	primary := declared.PrimaryKey(pair.Txid, point.Index)
	require.NoError(t, f.lookupDB.Put(append([]byte(ns+"\x00p:"), primary...), []byte("{"), nil))
	receipt := append([]byte(ns+"\x00x:"), primary...)

	service, ok := f.eng.GetLookupService(commitDeclaredService)
	require.True(t, ok)
	f.eng.RegisterLookupService(commitDeclaredService, interruptedCorrection{service})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = completionFor(f.eng).CompleteOwed(t.Context(), f.eng, pair, false)
		t.Error("replay passed the interruption")
	}()
	<-stopped
	exists, err := f.lookupDB.Has(receipt, nil)
	require.NoError(t, err)
	require.True(t, exists)
	assertOwedBuiltinAbandonments(t, f.store, pair.Topic, 1, 1)

	for boot := range 2 {
		cfg.Storage = storage.NewForBoot(f.storageDB)
		eng, err := New(cfg)
		require.NoError(t, err)
		if boot == 1 {
			require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
		}
		entries, err := cfg.Storage.Abandonments()
		require.NoError(t, err)
		classes := make([]string, 0, len(entries))
		for _, entry := range entries {
			require.Equal(t, pair, entry.OwedPair)
			require.Equal(t, &point.Index, entry.Vout)
			require.Equal(t, commitDeclaredService, entry.Service)
			classes = append(classes, entry.ErrorClass)
		}
		want := []string{"fixture", damagedDeclaredClass}
		if boot == 1 {
			// Doctor resolves the earlier warning for the deleted output.
			want = []string{damagedDeclaredClass}
		}
		assert.ElementsMatch(t, want, classes)
		lifetime, err := cfg.Storage.AbandonmentCount(pair.Topic)
		require.NoError(t, err)
		assert.Equal(t, 2, lifetime)
		exists, err := f.lookupDB.Has(receipt, nil)
		require.NoError(t, err)
		require.False(t, exists)
		assertPending(t, registeredDeclaredService(t, eng), 0)
	}
}

func restoreLookupWrites(t *testing.T, cfg *Config) {
	t.Helper()
	require.NoError(t, cfg.LookupDB.Close())
	db, err := leveldb.OpenFile(filepath.Join(filepath.Dir(cfg.DeclaredDir), "lookup-ldb"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cfg.LookupDB = db
}

func assertRemovalOwed(t *testing.T, store *storage.Storage, pair storage.OwedPair) {
	t.Helper()
	record, err := store.ReadOwed(pair)
	require.NoError(t, err)
	if assert.NotNil(t, record) {
		assert.Empty(t, record.Failures)
		assert.Empty(t, record.Abandoned)
	}
	assert.False(t, store.BeginCompletionClaim(pair.Topic)())
	assertRemovalAbandonmentsEmpty(t, store, pair.Topic)
}

func assertRemovalSettled(t *testing.T, store *storage.Storage, pair storage.OwedPair) {
	t.Helper()
	record, err := store.ReadOwed(pair)
	require.NoError(t, err)
	assert.Nil(t, record)
	assert.True(t, store.BeginCompletionClaim(pair.Topic)())
	assertRemovalAbandonmentsEmpty(t, store, pair.Topic)
}

func assertRemovalAbandonmentsEmpty(t *testing.T, store *storage.Storage, topic string) {
	t.Helper()
	entries, err := store.Abandonments()
	require.NoError(t, err)
	assert.Empty(t, entries)
	lifetime, err := store.AbandonmentCount(topic)
	require.NoError(t, err)
	assert.Zero(t, lifetime)
}

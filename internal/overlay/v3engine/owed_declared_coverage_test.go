package v3engine

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestOwedDeclaredCoverageInvalidatedWhenServiceAbsent(t *testing.T) {
	for _, path := range []string{"boot", "retry", "doctor"} {
		for _, damaged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/damaged=%t", path, damaged), func(t *testing.T) {
				var cfg *Config
				fixture := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
				file := filepath.Join(cfg.DeclaredDir, commitDeclaredTopic+".json")
				backup := filepath.Join(t.TempDir(), "declaration.json")
				require.NoError(t, os.Rename(file, backup))
				empty, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "lookup"), nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = empty.Close() })
				cfg.LookupDB = empty
				restart := func() *engine.Engine {
					t.Helper()
					cfg.Storage = storage.NewForBoot(fixture.storageDB)
					eng, err := New(cfg)
					require.NoError(t, err)
					return eng
				}
				var eng *engine.Engine
				if path != "boot" {
					eng = restart()
				}
				pair := seedOwedDeclaredCoverage(t, fixture.declaredService, cfg.Storage)
				if damaged {
					require.NoError(t, fixture.storageDB.Put(fmt.Appendf(nil, "owe:%s:%s", pair.Topic, &pair.Txid), []byte{0xff}, nil))
				}
				switch path {
				case "boot":
					eng = restart()
				case "retry":
					RetryOwedDue(t.Context(), eng, time.Now())
				case "doctor":
					require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
				}
				require.False(t, eng.HasLookupService(commitDeclaredService))
				owed, err := cfg.Storage.HasOwed(pair.Topic, &pair.Txid)
				require.NoError(t, err)
				require.False(t, owed)

				require.NoError(t, os.Rename(backup, file))
				cfg.LookupDB = fixture.lookupDB
				constructor := newDeclaredLookup
				t.Cleanup(func() { newDeclaredLookup = constructor })
				reindexed := false
				newDeclaredLookup = func(d *declared.Declaration, db *leveldb.DB, e declaredlookup.Extractor, opts declaredlookup.Options) (*declaredlookup.LookupService, error) {
					var svc *declaredlookup.LookupService
					svc, err := constructor(d, db, bootExtractor{Extractor: e, block: func() {
						current, err := svc.HasCoverageMarker()
						require.NoError(t, err)
						require.False(t, current)
						reindexed = true
					}}, opts)
					return svc, err
				}
				eng = restart()
				require.True(t, eng.HasLookupService(commitDeclaredService))
				assertIndexes(t, eng, commitDeclaredService, []byte(`{}`), &transaction.Outpoint{Txid: pair.Txid})
				require.True(t, reindexed, "restored declaration trusted its old coverage marker")
				current, err := registeredDeclaredService(t, eng).HasCurrentCoverage()
				require.NoError(t, err)
				require.True(t, current)
			})
		}
	}
}

func TestOwedDeclaredCoverageKeptWhenServiceRegistered(t *testing.T) {
	fixture := newStallingEngine(t)
	service := fixture.declaredService
	pair := seedOwedDeclaredCoverage(t, service, fixture.store)
	require.NoError(t, completionFor(fixture.eng).CompleteOwed(t.Context(), fixture.eng, pair, false))
	current, err := service.HasCurrentCoverage()
	require.NoError(t, err)
	require.True(t, current)
	assertIndexes(t, fixture.eng, commitDeclaredService, []byte(`{}`), &transaction.Outpoint{Txid: pair.Txid})
}

func TestOwedDeclaredCoverageMarkerDeletedWhenBootDropsDamagedDebt(t *testing.T) {
	var cfg *Config
	fixture := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
	db := fixture.lookupDB // Match the daemon's shared store for engine and lookup keys.
	pair := seedOwedDeclaredCoverage(t, fixture.declaredService, storage.New(db))
	require.NoError(t, os.Remove(filepath.Join(cfg.DeclaredDir, pair.Topic+".json")))
	// A missing fence sends the damaged debt through boot staging before replay.
	require.NoError(t, db.Delete(fmt.Appendf(nil, "appl3:%s:%s", pair.Topic, &pair.Txid), nil))
	require.NoError(t, db.Put(fmt.Appendf(nil, "owe:%s:%s", pair.Topic, &pair.Txid), []byte{0xff}, nil))
	cfg.Storage = storage.NewForBoot(db)
	eng, err := New(cfg)
	require.NoError(t, err)
	require.False(t, eng.HasLookupService(commitDeclaredService))
	current, err := fixture.declaredService.HasCoverageMarker()
	require.NoError(t, err)
	require.False(t, current)
	record, err := cfg.Storage.ReadOwed(pair)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.True(t, record.BootSweep)
}

func seedOwedDeclaredCoverage(t *testing.T, service *declaredlookup.LookupService, store *storage.Storage) storage.OwedPair {
	t.Helper()
	current, err := service.HasCoverageMarker()
	require.NoError(t, err)
	require.True(t, current)
	beef, _, txid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 1))
	require.NoError(t, err)
	token := fixtureIntentToken(1)
	require.NoError(t, service.PrepareTransitions(txid, token, []uint32{0}, nil))
	ctx := declaredlookup.WithIntentToken(t.Context(), token)
	require.NoError(t, store.InsertOutputs(ctx, commitDeclaredTopic, txid, []uint32{0}, nil, beef, nil))
	return storage.OwedPair{Topic: commitDeclaredTopic, Txid: *txid}
}

package v3engine

import (
	"context"
	"errors"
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

func TestOwedDeclaredServiceAbsent(t *testing.T) {
	for _, reason := range []string{"seed-refusal", "unreadable-file", "unregistered"} {
		t.Run(reason, func(t *testing.T) {
			var cfg *Config
			fixture := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
			loaded, refused := declared.LoadDir(cfg.DeclaredDir, ReservedTopicNames())
			require.Empty(t, refused)
			require.Len(t, loaded, 1)
			item := loaded[0]
			file := filepath.Join(cfg.DeclaredDir, item.File)
			var register func()
			cfg.OnDeclaredLoad = func(_ []declared.Loaded, refused []declared.Refused, _ map[string]*declaredlookup.LookupService, _ map[string]bool) {
				require.Len(t, refused, 1)
			}
			switch reason {
			case "seed-refusal":
				cfg.SeedRefused = []declared.Refused{{File: item.File, Fingerprint: item.Fingerprint, Code: declared.CodeUnsafeFile}}
			case "unreadable-file":
				require.NoError(t, os.Chmod(file, 0))
			case "unregistered":
				cfg.OnDeclaredLoad = nil
				cfg.BeforeCompletionBoot = func(eng *engine.Engine) {
					service, ok := eng.GetLookupService(commitDeclaredService)
					require.True(t, ok)
					eng.UnregisterLookupService(commitDeclaredService)
					register = func() { eng.RegisterLookupService(commitDeclaredService, service) }
				}
			}

			beef, _, txid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 1))
			require.NoError(t, err)
			service := fixture.declaredService
			current, err := service.HasCurrentCoverage()
			require.NoError(t, err)
			require.True(t, current)
			token := fixtureIntentToken(1)
			require.NoError(t, service.PrepareTransitions(txid, token, []uint32{0}, nil))
			ctx := declaredlookup.WithIntentToken(t.Context(), token)
			pair := storage.OwedPair{Topic: commitDeclaredTopic, Txid: *txid}
			require.NoError(t, fixture.store.InsertOutputs(ctx, pair.Topic, txid, []uint32{0}, nil, beef, nil))
			restart := func() *engine.Engine {
				t.Helper()
				cfg.Storage = storage.NewForBoot(fixture.storageDB)
				eng, err := New(cfg)
				require.NoError(t, err)
				return eng
			}
			checkHeld := func(eng *engine.Engine) {
				t.Helper()
				require.False(t, eng.HasLookupService(commitDeclaredService))
				record, err := cfg.Storage.ReadOwed(pair)
				require.NoError(t, err)
				require.NotNil(t, record)
				require.Equal(t, &token, record.Intent)
				require.Empty(t, record.Failures)
				require.False(t, cfg.Storage.BeginCompletionClaim(pair.Topic)())
				assertPending(t, service, 1)
			}
			checkHeld(restart())
			eng := restart()
			require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
			checkHeld(eng)

			if register != nil {
				register()
				service = registeredDeclaredService(t, eng)
				current, err := service.HasCurrentCoverage()
				require.NoError(t, err)
				require.False(t, current)
				RetryOwedDue(t.Context(), eng, time.Now())
			} else {
				cfg.SeedRefused, cfg.OnDeclaredLoad = nil, nil
				require.NoError(t, os.Chmod(file, 0o640))
				cfg.BeforeCompletionBoot = func(eng *engine.Engine) {
					service = registeredDeclaredService(t, eng)
					assertPending(t, service, 1)
					current, err := service.HasCurrentCoverage()
					require.NoError(t, err)
					require.False(t, current)
				}
				eng = restart()
			}
			record, err := cfg.Storage.ReadOwed(pair)
			require.NoError(t, err)
			require.Nil(t, record)
			assertPending(t, service, 0)
			current, err = service.HasCurrentCoverage()
			require.NoError(t, err)
			require.True(t, current)
			assertIndexes(t, eng, commitDeclaredService, []byte(`{}`), &transaction.Outpoint{Txid: *txid})
		})
	}
}

func TestOwedDeclaredAdmissionTimeErrorClassification(t *testing.T) {
	for _, name := range []string{"validation", "storage-read"} {
		t.Run(name, func(t *testing.T) {
			providerErr := errors.New("fixture admission time validation failed")
			transient := name == "storage-read"
			if transient {
				providerErr = fmt.Errorf("fixture timestamp: %w", storage.WrapReadError(leveldb.ErrClosed))
			}
			constructor := newDeclaredLookup
			t.Cleanup(func() { newDeclaredLookup = constructor })
			newDeclaredLookup = func(d *declared.Declaration, db *leveldb.DB, e declaredlookup.Extractor, opts declaredlookup.Options) (*declaredlookup.LookupService, error) {
				opts.AdmissionTime = func(context.Context, string, *transaction.Outpoint) (int64, error) {
					return 0, providerErr
				}
				return constructor(d, db, e, opts)
			}
			fixture := newStallingEngine(t)
			beef, _, txid, err := transaction.ParseBeef(uniqueDeclaredBEEF(t, 1))
			require.NoError(t, err)
			pair := storage.OwedPair{Topic: commitDeclaredTopic, Txid: *txid}
			require.NoError(t, fixture.store.InsertOutputs(t.Context(), pair.Topic, txid, []uint32{0}, nil, beef, nil))
			start := time.Unix(3600, 0)
			for attempt := range 8 {
				RetryOwedDue(t.Context(), fixture.eng, start.Add(time.Duration(attempt)*4*time.Hour))
			}
			record, err := fixture.store.ReadOwed(pair)
			require.NoError(t, err)
			entries, err := fixture.store.Abandonments()
			require.NoError(t, err)
			if transient {
				require.NotNil(t, record)
				require.Empty(t, record.Failures)
				require.Empty(t, entries)
				require.False(t, fixture.store.BeginCompletionClaim(pair.Topic)())
				return
			}
			require.Nil(t, record)
			require.Len(t, entries, 1)
			require.Equal(t, commitDeclaredService, entries[0].Service)
			require.True(t, fixture.store.BeginCompletionClaim(pair.Topic)())
		})
	}
}

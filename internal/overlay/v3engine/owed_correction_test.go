package v3engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

const damagedDeclaredClass = "damaged_declared_record"

func TestOwedDeclaredCorrectionDamage(t *testing.T) {
	for _, cut := range []string{"removed", "spent", "replaced", "swept", "interrupted", "read-error", "normal"} {
		t.Run(cut, func(t *testing.T) {
			var cfg *Config
			var logs bytes.Buffer
			fixture := newStallingEngineQuota(t, nil, 0, func(c *Config) {
				cfg = c
				c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			})
			pair := seedOwedDeclaredCoverage(t, fixture.declaredService, fixture.store)
			point := &transaction.Outpoint{Txid: pair.Txid}
			loaded, refused := declared.LoadDir(cfg.DeclaredDir, ReservedTopicNames())
			require.Empty(t, refused)
			require.Len(t, loaded, 1)
			namespace := DeclaredNamespace(pair.Topic, loaded[0].Fingerprint)
			key := append([]byte(namespace+"\x00p:"), declared.PrimaryKey(pair.Txid, 0)...)
			value := []byte("{")
			switch cut {
			case "spent":
				// A valid record at another identity must be treated as damage.
				value = fmt.Appendf(nil, `{"outpoint":%q,"captures":[],"indexes":[]}`, declared.PrimaryKey(pair.Txid, 1))
				_, spender := quotaTestBeef(t, 2)
				require.NoError(t, fixture.store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{point}, pair.Topic, spender.TxID()))
			case "replaced":
			case "swept":
				require.NoError(t, fixture.storageDB.Delete(fmt.Appendf(nil, "owe:%s:%s", pair.Topic, pair.Txid), nil))
				require.NoError(t, fixture.storageDB.Delete(fmt.Appendf(nil, "appl3:%s:%s", pair.Topic, pair.Txid), nil))
				staged, err := fixture.store.StageUnappliedPair(storage.UnappliedPair{OwedPair: pair, Vouts: []uint32{0}})
				require.NoError(t, err)
				require.True(t, staged)
			default:
				require.NoError(t, fixture.store.DeleteOutput(t.Context(), point, pair.Topic))
			}
			if cut == "normal" {
				value = []byte(`{"captures":[],"indexes":[]}`)
			}
			require.NoError(t, fixture.lookupDB.Put(key, value, nil))
			if cut == "interrupted" {
				service, ok := fixture.eng.GetLookupService(commitDeclaredService)
				require.True(t, ok)
				fixture.eng.RegisterLookupService(commitDeclaredService, interruptedCorrection{service})
				stopped := make(chan struct{})
				go func() {
					defer close(stopped)
					_ = completionFor(fixture.eng).CompleteOwed(t.Context(), fixture.eng, pair, false)
					t.Error("replay passed the interruption")
				}()
				<-stopped
				// The lookup batch committed. The owed store has not counted it yet.
				exists, err := fixture.lookupDB.Has(key, nil)
				require.NoError(t, err)
				require.False(t, exists)
				assertPending(t, fixture.declaredService, 0)
				entries, err := fixture.store.Abandonments()
				require.NoError(t, err)
				require.Empty(t, entries)
			}

			for range 2 {
				cfg.Storage = storage.NewForBoot(fixture.storageDB)
				if cut == "read-error" {
					cfg.Storage = storage.NewForBoot(correctionReadFault{
						DB: fixture.storageDB, key: fmt.Sprintf("ovl3:%s:%s:0", pair.Topic, pair.Txid),
					})
				}
				eng, err := New(cfg)
				require.NoError(t, err)
				RetryOwedDue(t.Context(), eng, time.Now())
				require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
				owed, err := cfg.Storage.HasOwed(pair.Topic, &pair.Txid)
				require.NoError(t, err)
				require.Equal(t, cut == "read-error", owed)
				require.Equal(t, !owed, cfg.Storage.BeginCompletionClaim(pair.Topic)())
				entries, err := cfg.Storage.Abandonments()
				require.NoError(t, err)
				lifetime, err := cfg.Storage.AbandonmentCount(pair.Topic)
				require.NoError(t, err)
				service := registeredDeclaredService(t, eng)
				if cut == "read-error" {
					require.Empty(t, entries)
					require.Zero(t, lifetime)
					assertPending(t, service, 1)
					continue
				}
				if cut == "normal" {
					require.Empty(t, entries)
					require.Zero(t, lifetime)
				} else {
					require.Len(t, entries, 1)
					require.Equal(t, damagedDeclaredClass, entries[0].ErrorClass)
					require.Equal(t, commitDeclaredService, entries[0].Service)
					require.Equal(t, pair, entries[0].OwedPair)
					require.Equal(t, &point.Index, entries[0].Vout)
					require.Equal(t, 1, lifetime)
				}
				assertPending(t, service, 0)
				dirty, err := service.IsDirty()
				require.NoError(t, err)
				require.False(t, dirty)
				current, err := service.HasCurrentCoverage()
				require.NoError(t, err)
				require.True(t, current)
				answer, err := service.Lookup(t.Context(), &lookup.LookupQuestion{Service: commitDeclaredService, Query: []byte("{}")})
				require.NoError(t, err)
				require.Empty(t, answer.Formulas)
				require.Zero(t, service.StoredBytes())
				receipt := append([]byte(namespace+"\x00x:"), declared.PrimaryKey(pair.Txid, 0)...)
				exists, err := fixture.lookupDB.Has(receipt, nil)
				require.NoError(t, err)
				require.False(t, exists)
			}
			if cut != "read-error" && cut != "normal" {
				require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("error_class="+damagedDeclaredClass)))
			}
			for _, sensitive := range []string{point.Txid.String(), point.String(), "private read error", "declared lookup storage record is invalid"} {
				require.NotContains(t, logs.String(), sensitive)
			}
		})
	}
}

type interruptedCorrection struct{ engine.LookupService }

func (s interruptedCorrection) OutputNoLongerRetainedInHistory(ctx context.Context, point *transaction.Outpoint, topic string) error {
	_ = s.LookupService.OutputNoLongerRetainedInHistory(ctx, point, topic)
	runtime.Goexit()
	return nil
}

type correctionReadFault struct {
	*leveldb.DB
	key string
}

func (d correctionReadFault) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	if string(key) == d.key {
		return nil, errors.New("private read error")
	}
	return d.DB.Get(key, opts)
}

type correctionFailureLookup struct {
	engine.LookupService
	err error
}

func (s correctionFailureLookup) OutputNoLongerRetainedInHistory(_ context.Context, _ *transaction.Outpoint, _ string) error {
	return s.err
}

func TestOwedCorrectionPersistentFailure(t *testing.T) {
	for _, repair := range []bool{false, true} {
		t.Run(fmt.Sprintf("doctor=%t", repair), func(t *testing.T) {
			fixture := newStallingEngine(t)
			pair := seedOwedDeclaredCoverage(t, fixture.declaredService, fixture.store)
			require.NoError(t, fixture.store.DeleteOutput(t.Context(), &transaction.Outpoint{Txid: pair.Txid}, pair.Topic))
			service, ok := fixture.eng.GetLookupService(commitDeclaredService)
			require.True(t, ok)
			fixture.eng.RegisterLookupService(commitDeclaredService, correctionFailureLookup{service, errors.New("private callback error")})
			if repair {
				require.NoError(t, RepairOverlayCompletion(t.Context(), fixture.eng))
			} else {
				start := time.Now()
				for attempt := range 8 {
					// The seventh attempt is past the window. Count and time both matter.
					RetryOwedDue(t.Context(), fixture.eng, start.Add(time.Duration(attempt)*5*time.Hour))
					owed, err := fixture.store.ReadOwed(pair)
					require.NoError(t, err)
					if attempt < 7 {
						require.NotNil(t, owed)
						require.False(t, fixture.store.BeginCompletionClaim(pair.Topic)())
						require.Len(t, owed.Failures, 1)
						require.EqualValues(t, attempt+1, owed.Failures[0].Count)
					}
				}
			}
			owed, err := fixture.store.HasOwed(pair.Topic, &pair.Txid)
			require.NoError(t, err)
			require.False(t, owed)
			entries, err := fixture.store.Abandonments()
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, "other", entries[0].ErrorClass)
			assertPending(t, fixture.declaredService, 0)
		})
	}
}

func TestOwedDoctorClosesExistingAbandonmentOnDamagedReplacement(t *testing.T) {
	var cfg *Config
	var logs bytes.Buffer
	fixture := newStallingEngineQuota(t, nil, 0, func(c *Config) {
		cfg = c
		c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	_, point, pair := seedAbandonedDeclared(t, fixture, commitDeclaredService)
	require.NoError(t, completionFor(fixture.eng).CompleteOwed(t.Context(), fixture.eng, pair, false))
	loaded, refused := declared.LoadDir(cfg.DeclaredDir, ReservedTopicNames())
	require.Empty(t, refused)
	require.Len(t, loaded, 1)
	key := append([]byte(DeclaredNamespace(pair.Topic, loaded[0].Fingerprint)+"\x00p:"), declared.PrimaryKey(point.Txid, point.Index)...)
	require.NoError(t, fixture.lookupDB.Put(key, []byte("{"), nil))
	cfg.Storage = storage.NewForBoot(fixture.storageDB)
	eng, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
	require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
	entries, err := cfg.Storage.Abandonments()
	require.NoError(t, err)
	require.Empty(t, entries)
	lifetime, err := cfg.Storage.AbandonmentCount(pair.Topic)
	require.NoError(t, err)
	require.Equal(t, 1, lifetime)
	require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("error_class="+damagedDeclaredClass)))
	require.NotContains(t, logs.String(), point.Txid.String())
	assertPending(t, registeredDeclaredService(t, eng), 0)
}

package v3engine

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestOwedDisabledBuiltin(t *testing.T) {
	for _, mode := range []string{"existing", "swept", "enabled", "retry", "doctor"} {
		t.Run(mode, func(t *testing.T) {
			var cfg *Config
			f := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
			pair, question := seedOwedUsers(t, f)
			var previous *storage.OwedRecord
			if mode == "swept" {
				for _, prefix := range []string{"appl3:", "owe:"} {
					require.NoError(t, f.storageDB.Delete(fmt.Appendf(nil, "%s%s:%s", prefix, pair.Topic, pair.Txid), nil))
				}
			} else {
				var err error
				previous, err = f.store.ReadOwed(pair)
				require.NoError(t, err)
				require.NotNil(t, previous)
			}

			if mode != "enabled" {
				var own engine.LookupService
				enabled := []string{}
				if mode == "retry" || mode == "doctor" {
					enabled = []string{topics.UMPTopicName}
					cfg.BeforeCompletionBoot = func(eng *engine.Engine) {
						var ok bool
						own, ok = eng.GetLookupService(topics.UMPLookupServiceName)
						require.True(t, ok)
						eng.UnregisterLookupService(topics.UMPLookupServiceName)
					}
				}
				eng := restartOwedBuiltin(t, f, cfg, enabled)
				require.False(t, eng.HasLookupService(topics.UMPLookupServiceName))
				held, err := cfg.Storage.ReadOwed(pair)
				require.NoError(t, err)
				require.NotNil(t, held, "disabled lookup lost its debt at boot")
				if mode == "swept" {
					require.True(t, held.BootSweep)
					require.Equal(t, []uint32{0}, held.Vouts)
					previous = held
				}
				for i := range 9 {
					RetryOwedDue(t.Context(), eng, time.Unix(0, 0).Add(time.Duration(i)*24*time.Hour))
				}
				require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
				held, err = cfg.Storage.ReadOwed(pair)
				require.NoError(t, err)
				require.Equal(t, previous, held)
				applied, err := cfg.Storage.DoesAppliedTransactionExist(t.Context(), &overlay.AppliedTransaction{Topic: pair.Topic, Txid: &pair.Txid})
				require.NoError(t, err)
				require.True(t, applied)
				require.False(t, cfg.Storage.BeginCompletionClaim(pair.Topic)())
				require.True(t, cfg.Storage.BeginCompletionClaim(commitDeclaredTopic)())
				assertOwedBuiltinAbandonments(t, cfg.Storage, pair.Topic, 0, 0)
				if own != nil {
					eng.RegisterLookupService(topics.UMPLookupServiceName, own)
					assertOwedUsersSnapshot(t, eng, question, pair, 0, false)
					if mode == "retry" {
						RetryOwedDue(t.Context(), eng, time.Unix(0, 0).Add(10*24*time.Hour))
					} else {
						require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
					}
					assertCompletedUsers(t, cfg.Storage, eng, question, pair)
					return
				}
			}

			cfg.BeforeCompletionBoot = func(eng *engine.Engine) {
				assertOwedUsersSnapshot(t, eng, question, pair, 0, false)
			}
			eng := restartOwedBuiltin(t, f, cfg, []string{topics.UMPTopicName})
			assertCompletedUsers(t, cfg.Storage, eng, question, pair)
			require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
			assertCompletedUsers(t, cfg.Storage, eng, question, pair)
		})
	}
}

func TestOwedDisabledBuiltinKeepsDamagedFence(t *testing.T) {
	var cfg *Config
	var logs lockedBuffer
	f := newStallingEngineQuota(t, nil, 0, func(c *Config) {
		cfg = c
		cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	pair, question := seedOwedUsers(t, f)
	owedKey := fmt.Appendf(nil, "owe:%s:%s", pair.Topic, pair.Txid)
	fenceKey := fmt.Appendf(nil, "appl3:%s:%s", pair.Topic, pair.Txid)
	before, err := f.storageDB.Get(owedKey, nil)
	require.NoError(t, err)
	damaged := []byte("private fixture fence")
	require.NoError(t, f.storageDB.Put(fenceKey, damaged, nil))

	eng := restartOwedBuiltin(t, f, cfg, []string{})
	require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
	after, err := f.storageDB.Get(owedKey, nil)
	require.NoError(t, err)
	require.Equal(t, before, after)
	fence, err := f.storageDB.Get(fenceKey, nil)
	require.NoError(t, err)
	require.Equal(t, damaged, fence)
	assertOwedBuiltinAbandonments(t, cfg.Storage, pair.Topic, 0, 0)
	require.Contains(t, logs.String(), `msg="overlay completion attempt failed" error_class=builtin_lookup_unavailable`)
	require.NotContains(t, logs.String(), string(damaged))
	require.NotContains(t, logs.String(), pair.Txid.String())

	eng = restartOwedBuiltin(t, f, cfg, []string{topics.UMPTopicName})
	assertOwedUsersSnapshot(t, eng, question, pair, 1, true)
	assertOwedBuiltinAbandonments(t, cfg.Storage, pair.Topic, 1, 1)
}

func TestOwedDisabledBuiltinAbandonment(t *testing.T) {
	var cfg *Config
	f := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
	pair, question := seedOwedUsers(t, f)
	added, err := f.store.AbandonLookup(pair, storage.AbandonedLookup{
		Vout: 0, Service: topics.UMPLookupServiceName, ErrorClass: "fixture_callback_failure",
	})
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, f.store.InsertAppliedTransaction(t.Context(), &overlay.AppliedTransaction{Topic: pair.Topic, Txid: &pair.Txid}))
	entries, err := f.store.Abandonments()
	require.NoError(t, err)
	require.Len(t, entries, 1)

	eng := restartOwedBuiltin(t, f, cfg, []string{})
	require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
	after, err := cfg.Storage.Abandonments()
	require.NoError(t, err)
	require.Equal(t, entries, after, "doctor lost the recoverable entry while the lookup was disabled")

	eng = restartOwedBuiltin(t, f, cfg, []string{topics.UMPTopicName})
	require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
	assertOwedUsersSnapshot(t, eng, question, pair, 1, true)
	assertOwedBuiltinAbandonments(t, cfg.Storage, pair.Topic, 0, 1)
}

func seedOwedUsers(t *testing.T, f *stallingEngine) (storage.OwedPair, *lookup.LookupQuestion) {
	t.Helper()
	presentation := bytes.Repeat([]byte{0xa1}, 32)
	tagged := buildUMPTaggedBEEF(t, presentation, bytes.Repeat([]byte{0xb2}, 32), false)
	beef, _, txid, err := transaction.ParseBeef(tagged.Beef)
	require.NoError(t, err)
	pair := storage.OwedPair{Topic: topics.UMPTopicName, Txid: *txid}
	require.NoError(t, f.store.InsertOutputs(t.Context(), pair.Topic, txid, []uint32{0}, nil, beef, nil))
	query, err := json.Marshal(topics.UMPLookupQuery{PresentationHash: hex.EncodeToString(presentation)})
	require.NoError(t, err)
	return pair, &lookup.LookupQuestion{Service: topics.UMPLookupServiceName, Query: query}
}

func restartOwedBuiltin(t *testing.T, f *stallingEngine, cfg *Config, topics []string) *engine.Engine {
	t.Helper()
	cfg.Storage, cfg.BuiltinTopics = storage.NewForBoot(f.storageDB), topics
	eng, err := New(cfg)
	require.NoError(t, err)
	return eng
}

func assertOwedUsersSnapshot(t *testing.T, eng *engine.Engine, query *lookup.LookupQuestion, pair storage.OwedPair, count int, current bool) {
	t.Helper()
	service, ok := eng.GetLookupService(query.Service)
	require.True(t, ok)
	complete := service.(interface {
		LookupAll(context.Context, *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error)
	})
	records, total, settled, err := complete.LookupAll(t.Context(), query)
	require.NoError(t, err)
	require.Equal(t, current, settled)
	require.Equal(t, count, total)
	require.Len(t, records, count)
	if count == 1 {
		require.Equal(t, &transaction.Outpoint{Txid: pair.Txid}, records[0].Outpoint)
	}
}

func assertCompletedUsers(t *testing.T, store *storage.Storage, eng *engine.Engine, question *lookup.LookupQuestion, pair storage.OwedPair) {
	t.Helper()
	assertOwedUsersSnapshot(t, eng, question, pair, 1, true)
	owed, err := store.ReadOwed(pair)
	require.NoError(t, err)
	require.Nil(t, owed)
	assertOwedBuiltinAbandonments(t, store, pair.Topic, 0, 0)
}

func assertOwedBuiltinAbandonments(t *testing.T, store *storage.Storage, topic string, wantActive, wantLifetime int) {
	t.Helper()
	active, _, err := store.ActiveAbandonmentCounts(topic)
	require.NoError(t, err)
	require.Equal(t, wantActive, active)
	entries, err := store.Abandonments()
	require.NoError(t, err)
	require.Len(t, entries, wantActive)
	lifetime, err := store.AbandonmentCount(topic)
	require.NoError(t, err)
	require.Equal(t, wantLifetime, lifetime)
}

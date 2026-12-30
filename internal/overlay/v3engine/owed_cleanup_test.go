package v3engine

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

const owedKVTopic, owedKVService = topics.KVStoreTopicName, topics.KVStoreLookupServiceName

type owedCorrectionFault struct {
	lateOwedAdmission
	fault error
}

func (l *owedCorrectionFault) failOnce(ctx context.Context, topic string) error {
	if ctx.Value(owedReplayKey{}) != nil && topic == owedKVTopic {
		err := l.fault
		l.fault = nil
		return err
	}
	return nil
}

func (l *owedCorrectionFault) OutputSpent(ctx context.Context, event *engine.OutputSpent) error {
	if err := l.failOnce(ctx, event.Topic); err != nil {
		return err
	}
	return l.LookupService.OutputSpent(ctx, event)
}

func (l *owedCorrectionFault) OutputNoLongerRetainedInHistory(ctx context.Context, point *transaction.Outpoint, topic string) error {
	if err := l.failOnce(ctx, topic); err != nil {
		return err
	}
	return l.LookupService.OutputNoLongerRetainedInHistory(ctx, point, topic)
}

func TestOwedCorrectionRecovery(t *testing.T) {
	for _, cut := range []string{"spent-retained", "spent-then-deleted", "deleted", "boot"} {
		t.Run(cut, func(t *testing.T) {
			var cfg *Config
			eng, _ := newTestEngineWith(t, func(c *Config) { cfg = c })
			completion := completionFor(eng)
			store := completion.store
			kv, ok := eng.GetLookupService(owedKVService)
			require.True(t, ok)
			tx, unlock := owedKVStoreTx(t)
			point := &transaction.Outpoint{Txid: *tx.TxID()}
			pair := storage.OwedPair{Topic: owedKVTopic, Txid: point.Txid}
			beef, err := transaction.NewBeefFromTransaction(tx)
			require.NoError(t, err)
			require.NoError(t, store.InsertOutputs(t.Context(), owedKVTopic, tx.TxID(), []uint32{0}, nil, beef, nil))
			// Hydration can find this other topic's primary after KVStore's
			// primary has gone, so a stale formula is still observable.
			const other = "tm_other"
			require.NoError(t, store.InsertOutputs(t.Context(), other, tx.TxID(), []uint32{0}, nil, beef, nil))
			require.NoError(t, store.InsertAppliedTransaction(t.Context(), &overlay.AppliedTransaction{Topic: other, Txid: tx.TxID()}))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			failure := errors.New("transient correction failure")
			fault := &owedCorrectionFault{fault: failure}
			fault.LookupService = kv
			fault.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
				switch cut {
				case "spent-retained", "spent-then-deleted":
					_, err := spendOwedKVOutput(t, eng, tx, unlock)
					require.NoError(t, err)
				default:
					require.NoError(t, store.DeleteOutput(ctx, point, owedKVTopic))
				}
				require.NoError(t, kv.OutputAdmittedByTopic(ctx, event))
				if cut == "boot" {
					// Stop this worker after the late write, before S4 can recheck.
					runtime.Goexit()
				}
				cancel()
				return nil
			}
			eng.RegisterLookupService(owedKVService, fault)
			if cut == "boot" {
				done := make(chan struct{})
				go func() {
					defer close(done)
					_ = completion.CompleteOwed(ctx, eng, pair, false)
					t.Error("replay returned past the simulated stop")
				}()
				<-done
			} else {
				err := completion.CompleteOwed(ctx, eng, pair, false)
				require.ErrorIs(t, err, context.Canceled)
				require.ErrorIs(t, err, failure)
			}
			require.Equal(t, 1, store.OwedCount(owedKVTopic))
			question := &lookup.LookupQuestion{Service: owedKVService, Query: json.RawMessage(`{"key":"owed"}`)}
			stale, err := lookupguard.Lookup(t.Context(), eng, question, 0)
			require.NoError(t, err)
			require.Len(t, stale.Answer.Outputs, 1, "late write must be visible before cleanup")
			if cut == "spent-then-deleted" {
				require.NoError(t, store.DeleteOutput(t.Context(), point, owedKVTopic))
			}
			if cut == "boot" {
				eng, err = New(cfg)
			} else {
				err = completion.CompleteOwed(t.Context(), eng, pair, false)
			}
			require.NoError(t, err)
			require.Zero(t, store.OwedCount(owedKVTopic))
			result, err := lookupguard.Lookup(t.Context(), eng, question, 0)
			require.NoError(t, err)
			require.Empty(t, result.Answer.Outputs, "debt cleared with a stale lookup row")
		})
	}
}

type originalSpendFault struct {
	engine.LookupService
	fault error
	calls int
}

func (l *originalSpendFault) OutputSpent(ctx context.Context, event *engine.OutputSpent) error {
	if event.Topic == owedKVTopic {
		l.calls++
		if l.calls == 1 {
			return l.fault
		}
	}
	return l.LookupService.OutputSpent(ctx, event)
}

func TestOwedOriginalSpendDoesNotDirty(t *testing.T) {
	eng, _ := newTestEngine(t)
	completion := completionFor(eng)
	store := completion.store
	kv, ok := eng.GetLookupService(owedKVService)
	require.True(t, ok)
	counted := kv.(detachedLookup).inner.(countingLookup)
	fault := &originalSpendFault{LookupService: counted.inner, fault: errors.New("transient original spend failure")}
	counted.inner = fault
	eng.RegisterLookupService(owedKVService, wrapLookup(owedKVService, counted))

	parent, unlock := owedKVStoreTx(t)
	beef, err := transaction.NewBeefFromTransaction(parent)
	require.NoError(t, err)
	require.NoError(t, store.InsertOutputs(t.Context(), owedKVTopic, parent.TxID(), []uint32{0}, nil, beef, nil))
	_, err = spendOwedKVOutput(t, eng, parent, unlock)
	require.ErrorIs(t, err, fault.fault)
	require.Equal(t, 1, store.OwedCount(owedKVTopic), "child must abort before it adds debt")

	pair := storage.OwedPair{Topic: owedKVTopic, Txid: *parent.TxID()}
	require.NoError(t, completion.CompleteOwed(t.Context(), eng, pair, false))
	require.Equal(t, 2, fault.calls)
	require.Zero(t, store.OwedCount(owedKVTopic))
	dirty, err := store.LookupIndexIncomplete(owedKVTopic, "")
	require.NoError(t, err)
	require.False(t, dirty, "successful replay left a persistent marker")
	require.False(t, health.Default.Snapshot().LookupIndexIncomplete)
	require.True(t, overlayctx.BeginCompletionClaim(store, owedKVTopic)())
}

func TestOwedSpendAfterReplayRecheck(t *testing.T) {
	t.Cleanup(health.Default.Reset)
	eng, _ := newTestEngine(t)
	completion := completionFor(eng)
	store := completion.store
	kv, ok := eng.GetLookupService(owedKVService)
	require.True(t, ok)
	counted := kv.(detachedLookup).inner.(countingLookup)
	fault := &originalSpendFault{LookupService: counted.inner, fault: errors.New("transient original spend failure")}
	counted.inner = fault
	kv = wrapLookup(owedKVService, counted)

	parent, unlock := owedKVStoreTx(t)
	parent.AddOutput(parent.Outputs[0])
	beef, err := transaction.NewBeefFromTransaction(parent)
	require.NoError(t, err)
	require.NoError(t, store.InsertOutputs(t.Context(), owedKVTopic, parent.TxID(), []uint32{0, 1}, nil, beef, nil))
	pair := storage.OwedPair{Topic: owedKVTopic, Txid: *parent.TxID()}
	eng.RegisterLookupService(owedKVService, lateOwedAdmission{LookupService: kv, admit: func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		if event.OutputIndex == 1 {
			// Vout 0 has passed replay's correction read. The original
			// spend mutates storage, then fails to remove the lookup row.
			_, err := spendOwedKVOutput(t, eng, parent, unlock)
			require.ErrorIs(t, err, fault.fault)
		}
		return kv.OutputAdmittedByTopic(ctx, event)
	}})
	_ = completion.CompleteOwed(t.Context(), eng, pair, false)
	rows, err := kv.Lookup(t.Context(), &lookup.LookupQuestion{Service: owedKVService, Query: json.RawMessage(`{"key":"owed"}`)})
	require.NoError(t, err)
	dirty, err := store.LookupIndexIncomplete(owedKVTopic, "")
	require.NoError(t, err)
	for _, row := range rows.Formulas {
		if row.Outpoint != nil && row.Outpoint.Txid == pair.Txid && row.Outpoint.Index == 0 {
			require.True(t, dirty || store.OwedCount(owedKVTopic) > 0, "lookup still serves spent vout 0 without debt or a marker")
		}
	}
}

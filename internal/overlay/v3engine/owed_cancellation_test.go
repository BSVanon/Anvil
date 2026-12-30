package v3engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

type lateOwedAdmission struct {
	engine.LookupService
	admit func(context.Context, *engine.OutputAdmittedByTopic) error
}

func (l lateOwedAdmission) OutputAdmittedByTopic(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
	if ctx.Value(owedReplayKey{}) != nil && event.Topic == topics.KVStoreTopicName {
		return l.admit(ctx, event)
	}
	return l.LookupService.OutputAdmittedByTopic(ctx, event)
}

func TestCancelledOwedAdmissionCorrectsLookup(t *testing.T) {
	const topic, service = topics.KVStoreTopicName, topics.KVStoreLookupServiceName
	for _, name := range []string{"spent", "deleted"} {
		t.Run(name, func(t *testing.T) {
			eng, _ := newTestEngine(t)
			completion := completionFor(eng)
			kv, ok := eng.GetLookupService(service)
			require.True(t, ok)
			tx, unlock := owedKVStoreTx(t)
			point := &transaction.Outpoint{Txid: *tx.TxID()}
			pair := storage.OwedPair{Topic: topic, Txid: point.Txid}
			beef, err := transaction.NewBeefFromTransaction(tx)
			require.NoError(t, err)
			require.NoError(t, completion.store.InsertOutputs(t.Context(), topic, tx.TxID(), []uint32{0}, nil, beef, nil))
			atomicBEEF, err := beef.AtomicBytes(tx.TxID())
			require.NoError(t, err)
			require.NoError(t, kv.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{Topic: topic, AtomicBEEF: atomicBEEF}))

			question := &lookup.LookupQuestion{Service: service, Query: json.RawMessage(`{"key":"owed"}`)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			eng.RegisterLookupService(service, lateOwedAdmission{LookupService: kv, admit: func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
				// Put the spend or deletion after replay has read the live
				// primary and before its admission updates the index.
				if name == "spent" {
					child, err := spendOwedKVOutput(t, eng, tx, unlock)
					require.NoError(t, err)
					present, spent, spender, err := completion.store.CompletionOutput(topic, point)
					require.NoError(t, err)
					require.True(t, present && spent)
					require.Equal(t, child.TxID(), spender)
				} else {
					require.NoError(t, completion.store.DeleteOutput(t.Context(), point, topic))
					require.NoError(t, kv.OutputNoLongerRetainedInHistory(t.Context(), point, topic))
				}
				index, err := kv.Lookup(ctx, question)
				require.NoError(t, err)
				require.Empty(t, index.Formulas, "spend or deletion must remove the original row")
				require.NoError(t, kv.OutputAdmittedByTopic(ctx, event))
				index, err = kv.Lookup(ctx, question)
				require.NoError(t, err)
				require.Len(t, index.Formulas, 1, "late admission must write the lookup row")
				require.Equal(t, point, index.Formulas[0].Outpoint)
				cancel()
				return nil
			}})
			require.ErrorIs(t, completion.CompleteOwed(ctx, eng, pair, false), context.Canceled)
			owed, err := completion.store.HasOwed(topic, tx.TxID())
			require.NoError(t, err)
			require.True(t, owed)

			result, err := lookupguard.Lookup(t.Context(), eng, question, 0)
			require.NoError(t, err)
			require.Empty(t, result.Answer.Outputs, "ordinary lookup after cancelled admission")
			require.NoError(t, completion.CompleteOwed(t.Context(), eng, pair, false))
			owed, err = completion.store.HasOwed(topic, tx.TxID())
			require.NoError(t, err)
			require.False(t, owed)
			// Hydration alone hides deleted outputs even if the index still
			// points to them. Inspect the service's raw lookup formulas.
			index, err := kv.Lookup(t.Context(), question)
			require.NoError(t, err)
			require.Empty(t, index.Formulas, "debt cleared with a stale row in the index")
		})
	}
}

func spendOwedKVOutput(t *testing.T, eng *engine.Engine, parent *transaction.Transaction, unlock *pushdrop.Unlocker) (*transaction.Transaction, error) {
	t.Helper()
	child := transaction.NewTransaction()
	child.AddInputFromTx(parent, 0, nil)
	child.AddOutput(&transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}, Satoshis: 1})
	signed, err := unlock.Sign(child, 0)
	require.NoError(t, err)
	child.Inputs[0].UnlockingScript = signed
	_, err = Submit(t.Context(), eng, overlay.TaggedBEEF{
		Beef: encodeFixtureBEEF(t, child, true), Topics: []string{topics.KVStoreTopicName},
	}, engine.SubmitModeHistorical, nil)
	return child, err
}

func owedKVStoreTx(t *testing.T) (*transaction.Transaction, *pushdrop.Unlocker) {
	t.Helper()
	priv, err := ec.NewPrivateKey()
	require.NoError(t, err)
	w, err := wallet.NewCompletedProtoWallet(priv)
	require.NoError(t, err)
	protocol := wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "owed replay"}
	protoJSON, err := json.Marshal(protocol)
	require.NoError(t, err)
	pd := &pushdrop.PushDrop{Wallet: w}
	counterparty := wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}
	lock, err := pd.Lock(t.Context(), [][]byte{protoJSON, []byte("owed"), []byte("value"), priv.PubKey().Compressed()},
		protocol, "owed", counterparty, true, true, pushdrop.LockBefore)
	require.NoError(t, err)
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: lock, Satoshis: 2})
	return tx, pd.Unlock(t.Context(), protocol, "owed", counterparty, wallet.SignOutputsAll, false)
}

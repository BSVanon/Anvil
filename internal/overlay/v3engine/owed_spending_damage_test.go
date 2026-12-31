package v3engine

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestOwedSpendingBEEFDamageCount(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"shared", 1},
		{"distinct", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg *Config
			f := newStallingEngineQuota(t, nil, 0, func(c *Config) { cfg = c })
			scriptPubKey := script.Script{script.OpTRUE}
			output := func() *transaction.TransactionOutput {
				return &transaction.TransactionOutput{Satoshis: 1, LockingScript: &scriptPubKey}
			}
			tx := overlaytest.SpendingTx(t, output(), output())
			beef, err := transaction.NewBeefFromTransaction(tx)
			require.NoError(t, err)
			pair := storage.OwedPair{Topic: commitDeclaredTopic, Txid: *tx.TxID()}
			require.NoError(t, f.store.InsertOutputs(t.Context(), pair.Topic, &pair.Txid, []uint32{0, 1}, nil, beef, nil))

			spender := transaction.NewTransaction()
			spender.AddInputFromTx(tx, 0, nil)
			spender.Inputs[0].UnlockingScript = &script.Script{}
			if tc.want == 1 {
				spender.AddInputFromTx(tx, 1, nil)
				spender.Inputs[1].UnlockingScript = &script.Script{}
			}
			spender.AddOutput(output())
			for vout := range uint32(2) {
				if vout == 1 && tc.want == 2 {
					spender = transaction.NewTransaction()
					spender.AddInputFromTx(tx, 1, nil)
					spender.Inputs[0].UnlockingScript = &script.Script{}
					spender.AddOutput(output())
				}
				point := &transaction.Outpoint{Txid: pair.Txid, Index: vout}
				require.NoError(t, f.store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{point}, pair.Topic, spender.TxID()))
				require.NoError(t, f.storageDB.Put(storedBEEFKey(spender), []byte{0xff}, nil))
			}

			check := func() {
				owed, err := cfg.Storage.ReadOwed(pair)
				require.NoError(t, err)
				require.Nil(t, owed)
				assertOwedBuiltinAbandonments(t, cfg.Storage, pair.Topic, tc.want, tc.want)
				entries, err := cfg.Storage.Abandonments()
				require.NoError(t, err)
				for _, entry := range entries {
					require.Equal(t, storage.AbandonmentUnreadableSpendBEEF, entry.ErrorClass)
				}
			}
			for range 2 {
				eng := restartOwedBuiltin(t, f, cfg, cfg.BuiltinTopics)
				check()
				require.NoError(t, RepairOverlayCompletion(t.Context(), eng))
				check()
			}
		})
	}
}

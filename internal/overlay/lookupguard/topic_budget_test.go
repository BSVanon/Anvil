package lookupguard

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type hydrationStore struct {
	engine.Storage
	items map[chainhash.Hash]*transaction.Beef
}

func (s hydrationStore) FindOutput(_ context.Context, out *transaction.Outpoint, _ *string, _ *bool, includeBEEF bool) (*engine.Output, error) {
	item := &engine.Output{Outpoint: *out}
	if includeBEEF {
		item.Beef = s.items[out.Txid]
	}
	return item, nil
}

func (hydrationStore) LoadAncillaryBeef(context.Context, *engine.Output) error { return nil }

func TestBoundBinaryHydrationBudgetsBeforeMaterializing(t *testing.T) {
	store := hydrationStore{items: make(map[chainhash.Hash]*transaction.Beef)}
	var formulas []lookup.LookupFormula
	add := func(size, outputs int) {
		code := make(script.Script, size)
		tx := transaction.NewTransaction()
		tx.AddInput(&transaction.TransactionInput{SourceTXID: &chainhash.Hash{}, UnlockingScript: &script.Script{}})
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &code})
		for i := 1; i < outputs; i++ {
			tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
		}
		id := tx.TxID()
		store.items[*id] = &transaction.Beef{
			Version: transaction.BEEF_V2,
			Transactions: map[chainhash.Hash]*transaction.BeefTx{
				*id: {DataFormat: transaction.RawTx, Transaction: tx},
			},
		}
		for i := range outputs {
			formulas = append(formulas, lookup.LookupFormula{Outpoint: &transaction.Outpoint{Txid: *id, Index: uint32(i)}})
		}
	}
	add(384<<10, 32)
	add(4<<20, 1)
	add((4<<20)+4, 1)

	// Account for the new buffer as soon as the serializer creates it. This
	// includes a pending candidate even if the page ultimately rejects it.
	var peak int64
	materialized := 0
	serialize := func(beef *transaction.Beef, id *chainhash.Hash) ([]byte, error) {
		buf, err := beef.AtomicBytes(id)
		require.NoError(t, err)
		size, err := beefnorm.AtomicBEEFSize(beef, *id)
		require.NoError(t, err)
		require.Equal(t, size, int64(cap(buf)))
		materialized++
		peak += int64(cap(buf))
		require.LessOrEqual(t, peak, routeguard.LookupAllowance, "live BEEF buffers during materialization")
		return buf, nil
	}
	state := &queryState{limitJSON: false}
	ctx := context.WithValue(t.Context(), stateKey{}, state)
	answer, err := hydrateTopic(ctx, store, "tm_bound", nil, formulas, serialize)
	require.NoError(t, err)
	require.Equal(t, 2, materialized)
	require.Len(t, answer.Outputs, 33)
	require.True(t, state.topicResult.Truncated)
	require.Equal(t, 33, state.topicResult.Next)
}

func TestAtomicBEEFSizeMatchesSDKWithProofAndTxidOnly(t *testing.T) {
	parentID := chainhash.Hash{1}
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &parentID, UnlockingScript: &script.Script{}})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
	id := tx.TxID()
	duplicate := true
	proof := &transaction.MerklePath{
		BlockHeight: 300,
		Path: [][]*transaction.PathElement{{
			{Offset: 256, Hash: id},
			{Offset: 257, Duplicate: &duplicate},
		}},
	}
	for _, version := range []uint32{transaction.BEEF_V1, transaction.BEEF_V2} {
		beef := &transaction.Beef{
			Version: version,
			BUMPs:   []*transaction.MerklePath{nil, proof},
			Transactions: map[chainhash.Hash]*transaction.BeefTx{
				*id: {DataFormat: transaction.RawTxAndBumpIndex, Transaction: tx, BumpIndex: 1},
			},
		}
		size, err := beefnorm.AtomicBEEFSize(beef, *id)
		require.NoError(t, err)
		buf, err := beef.AtomicBytes(id)
		require.NoError(t, err)
		require.Equal(t, size, int64(cap(buf)))
	}
	beef := &transaction.Beef{
		Version: transaction.BEEF_V2,
		Transactions: map[chainhash.Hash]*transaction.BeefTx{
			*id:      {DataFormat: transaction.RawTx, Transaction: tx},
			parentID: {DataFormat: transaction.TxIDOnly, KnownTxID: &parentID},
		},
	}
	size, err := beefnorm.AtomicBEEFSize(beef, *id)
	require.NoError(t, err)
	buf, err := beef.AtomicBytes(id)
	require.NoError(t, err)
	require.Equal(t, size, int64(cap(buf)))
}

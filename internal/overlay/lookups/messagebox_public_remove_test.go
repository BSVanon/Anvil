package lookups

import (
	"encoding/hex"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestF3MessageBoxRepeatedRemoval(t *testing.T) {
	for _, protected := range []bool{true, false} {
		name := "public"
		if protected {
			name = "protected"
		}
		t.Run(name, func(t *testing.T) {
			f := newF3Fixture(t)
			identity := mbIdentity(t)
			a := mbBuildTx(t, identity, "https://public.example")
			b := mbBuildTx(t, identity, "https://spending.example")
			for _, tx := range []*transaction.Transaction{a, b} {
				f.engineAdmit(t, tx, tx == b && protected)
				require.NoError(t, f.OutputAdmittedByTopic(t.Context(), mbPayload(t, f.MessageBoxLookupService, tx, 0)))
			}
			require.NoError(t, f.idx.rebuild(t.Context()))
			op := &transaction.Outpoint{Txid: *b.TxID()}
			marker := f.idx.ready.Load()
			check := func(beforeSpend bool) {
				t.Helper()
				page, err := f.read(t, hex.EncodeToString(identity))
				require.NoError(t, err)
				require.True(t, marker == f.idx.ready.Load())
				if beforeSpend && !protected {
					require.Len(t, page.Adverts, 2)
				} else {
					require.Len(t, page.Adverts, 1)
					require.Equal(t, *a.TxID(), page.Adverts[0].Outpoint.Txid)
				}
				require.Zero(t, f.PublicAdvertIndexFailures())
			}
			check(true)
			require.NoError(t, f.OutputSpent(t.Context(), &engine.OutputSpent{Topic: mbTopic, Outpoint: op}))
			check(false)
			require.NoError(t, f.store.DeleteOutput(t.Context(), op, mbTopic))
			check(false)
			require.NoError(t, f.OutputNoLongerRetainedInHistory(t.Context(), op, mbTopic))
			check(false)
		})
	}
}

func TestF3MessageBoxRemovalDetectsWrongTimestamp(t *testing.T) {
	f := newF3Fixture(t)
	f3Seed(t, f, 1, "a", 1, "eifr")
	require.NoError(t, f.idx.rebuild(t.Context()))
	wrong := f3Seed(t, f, 1, "a", 2, "r")
	op, ok := publicOutpoint(wrong)
	require.True(t, ok)
	require.NoError(t, f.OutputEvicted(t.Context(), op))
	_, err := f.read(t, "a")
	require.ErrorIs(t, err, ErrPublicAdvertIndexNotReady)
	require.EqualValues(t, 1, f.PublicAdvertIndexFailures())
	require.NoError(t, f.idx.rebuild(t.Context()))
	page, err := f.read(t, "a")
	require.NoError(t, err)
	require.Empty(t, page.Adverts)
}

func TestF3MessageBoxRebuildDropsNoncanonicalReverse(t *testing.T) {
	f := newF3Fixture(t)
	key := f3Seed(t, f, 1, "a", 1, "eifr")
	op, ok := publicOutpoint(key)
	require.True(t, ok)
	alias := append(itemKey(mbPublicReverse, &op.Txid, op.Index), '0')
	require.NoError(t, f.db.Put(alias, key, nil))
	require.NoError(t, f.idx.rebuild(t.Context()))
	require.ErrorIs(t, f.dbHasError(alias), leveldb.ErrNotFound)
	require.Equal(t, key, f.pair(t, op))
}

func TestF3MessageBoxRebuildSkipsMalformedLiveItem(t *testing.T) {
	f := newF3Fixture(t)
	good := f3Seed(t, f, 1, "a", 1, "ei")
	damaged := f3Seed(t, f, 2, "a", 2, "eifr")
	op, ok := publicOutpoint(damaged)
	require.True(t, ok)
	require.NoError(t, f.db.Put(itemKey(mbItemPrefix, &op.Txid, op.Index), []byte("{"), nil))
	require.NoError(t, f.idx.rebuild(t.Context()))
	require.ErrorIs(t, f.dbHasError(damaged), leveldb.ErrNotFound)
	require.ErrorIs(t, f.dbHasError(itemKey(mbPublicReverse, &op.Txid, op.Index)), leveldb.ErrNotFound)
	require.EqualValues(t, 1, f.PublicAdvertIndexFailures())
	page, err := f.read(t, "a")
	require.NoError(t, err)
	require.Len(t, page.Adverts, 1)
	require.Equal(t, good, f.pair(t, page.Adverts[0].Outpoint))
}

package handles

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestResolvePartialKeyring(t *testing.T) {
	for _, extra := range []wallet.CertificateFieldNameUnder50Bytes{"Zeta", "profile"} {
		t.Run(string(extra)+"_alone", func(t *testing.T) {
			f := newResolveFixture(t)
			key := f.rowWithField(2, 1, point(1), extra, false)
			f.resolve(ReasonCertificateProfile)
			require.Equal(t, []bool{false}, f.calls[key])
		})
		t.Run(string(extra)+"_beside_launch", func(t *testing.T) {
			f := newResolveFixture(t)
			f.row(2, 1, false, point(1))
			f.rowWithField(3, 2, point(2), extra, false)
			f.resolve(ReasonAmbiguousBinding)
		})
	}
	t.Run("launch_with_unrevealed_userName", func(t *testing.T) {
		f := newResolveFixture(t)
		f.rowWithField(2, 1, point(1), "userName", false)
		found := f.resolve("")
		require.Equal(t, f.view.Rows[0].Outpoint.String(), found.Binding.CertificateOutpoint)
	})
}

func TestResolveSharedRevocation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mined bool
	}{{"mined", true}, {"unmined", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResolveFixture(t)
			f.req.Purpose, f.mined = PurposeValue, tc.mined
			rev := point(1)
			key := f.row(2, 1, false, rev)
			repeatLastCertificate(f, 5)
			f.e.tx.AddInput(&transaction.TransactionInput{
				SourceTXID: &rev.Txid, SourceTxOutIndex: rev.Index,
				UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
			})
			id := f.e.tx.TxID()
			f.e.tx.MerklePath.Path[0][0].Hash = id
			copy(f.e.header.MerkleRoot[:], id[:])

			var regularSeen atomic.Bool
			f.answer = func(_ string, fresh bool) scriptedWatchAnswer {
				if fresh {
					answer := f.e.spent()
					answer.result.SpentBy.Vin = 0
					answer.result.SpentBy.Confirmed = tc.mined
					return answer
				}
				answer := f.e.unspent()
				answer.result.Cached = true
				// The first observation forces the fresh spend check. A separate
				// regular walk can still return a usable cached unspent answer.
				age := 30 * time.Second
				if !regularSeen.Swap(true) {
					age = 70 * time.Second
				}
				answer.result.Chain.At = f.e.now.Add(-age)
				return answer
			}
			f.resolve(ReasonPeersUnconfirmed)
			require.Equal(t, []bool{false, true}, f.calls[key])
		})
	}
}

func TestResolveDistinctRevocationCalls(t *testing.T) {
	f := newResolveFixture(t)
	a := f.row(2, 1, false, point(1))
	repeatLastCertificate(f, 5)
	b := f.row(2, 2, false, point(2))
	repeatLastCertificate(f, 5)
	found := f.resolve("")
	require.Equal(t, f.view.Rows[0].Outpoint.String(), found.Binding.CertificateOutpoint)
	require.Equal(t, map[string][]bool{a: {false}, b: {false}}, f.calls)
}

func repeatLastCertificate(f *resolveFixture, copies int) {
	last := len(f.view.Rows) - 1
	row := f.view.Rows[last]
	tx := f.txs[row.Outpoint]
	delete(f.txs, row.Outpoint)
	f.view.Rows = f.view.Rows[:last]
	for range copies - 1 {
		tx.AddOutput(tx.Outputs[0])
	}
	row.Outpoint.Txid = *tx.TxID()
	for i := range tx.Outputs {
		row.Outpoint.Index = uint32(i)
		f.txs[row.Outpoint] = tx
		f.view.Rows = append(f.view.Rows, row)
	}
}

func TestResolveSharedRevocationAcrossSubjects(t *testing.T) {
	f := newResolveFixture(t)
	rev := point(1)
	key := f.row(2, 1, false, rev)
	f.rowWithField(3, 2, rev, "profile", false)

	f.resolve(ReasonAmbiguousBinding)
	require.Equal(t, []bool{false}, f.calls[key])
}

func TestResolveC8RefusedRow(t *testing.T) {
	f := newResolveFixture(t)
	raw, err := os.ReadFile("../overlay/topics/testdata/identity/neither-order.hex")
	require.NoError(t, err)
	vector, err := transaction.NewTransactionFromHex(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	tx := overlaytest.SpendingTx(t, vector.Outputs[0])
	_, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
	require.Equal(t, topics.Refused, verdict.Kind)

	// A stale candidate points at a real stored output that fails revalidation.
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	require.NoError(t, err)
	defer db.Close()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	store := storage.New(db)
	require.NoError(t, store.InsertOutputs(t.Context(), topics.IdentityTopicName, tx.TxID(), []uint32{0}, nil, beef, nil))
	snap, err := db.GetSnapshot()
	require.NoError(t, err)
	defer snap.Release()
	f.view.Rows = []CandidateRow{{Outpoint: transaction.Outpoint{Txid: *tx.TxID()}}}
	cfg := f.config()
	cfg.ReadFocus = func(_ context.Context, _ DecisionSnapshot, topic string, op *transaction.Outpoint, opts storage.FocusOptions) (storage.Focus, error) {
		return storage.ReadFocusView(snap, topic, op, opts)
	}
	f.r, err = New(cfg)
	require.NoError(t, err)
	f.resolve(ReasonPeersUnconfirmed)
	require.EqualValues(t, 1, f.r.nonconforming.Load())
	require.Empty(t, f.calls)
}

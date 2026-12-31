package storage

import (
	"slices"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type primaryScanDB struct {
	database
	reads map[string]int
	fail  string
}

func (db primaryScanDB) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	db.reads[string(key)]++
	if string(key) == db.fail {
		return nil, leveldb.ErrClosed
	}
	return db.database.Get(key, opts)
}

func TestScanTopicPrimaries(t *testing.T) {
	s, db := newStore(t)
	// More bad records than a full page, all before valid keys.
	for i := 0; i <= MaxTopicOutputPage; i++ {
		op := makeOutpoint(0, uint32(i))
		require.NoError(t, db.Put(outputKey(topicA, op), []byte("broken"), nil))
	}
	beef, tx := sizedBeef(t, 992, 2)
	require.NoError(t, s.InsertOutputs(t.Context(), topicA, tx.TxID(), []uint32{0, 1}, nil, beef, nil))
	live := &transaction.Outpoint{Txid: *tx.TxID()}
	spent := &transaction.Outpoint{Txid: live.Txid, Index: 1}
	require.NoError(t, s.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{spent}, topicA, makeHash(7)))
	want := map[string]TopicPrimaryOutcome{
		string(outputKey(topicA, live)):  TopicPrimaryLive,
		string(outputKey(topicA, spent)): TopicPrimarySpent,
	}
	for i, outcome := range []TopicPrimaryOutcome{TopicPrimaryAbsentBEEF, TopicPrimaryUnreadableBEEF, TopicPrimaryReadFailed} {
		op := makeOutpoint(byte(i+1), 0)
		require.NoError(t, s.InsertOutputs(t.Context(), topicA, &op.Txid, []uint32{0}, nil, nil, nil))
		want[string(outputKey(topicA, op))] = outcome
	}
	require.NoError(t, db.Put(beefKey(makeHash(2)), []byte("broken"), nil))
	require.NoError(t, s.InsertOutputs(t.Context(), topicB, makeHash(4), []uint32{0}, nil, nil, nil))
	fault := primaryScanDB{database: db, reads: make(map[string]int), fail: string(beefKey(makeHash(3)))}
	s.db = fault
	var keys []string
	err := s.ScanTopicPrimaries(t.Context(), topicA, func(row TopicPrimary) error {
		keys = append(keys, row.Key)
		require.NotNil(t, row.Outpoint)
		if outcome, ok := want[row.Key]; ok {
			require.Equal(t, outcome, row.Outcome)
			delete(want, row.Key)
		} else {
			require.Equal(t, TopicPrimaryUnreadable, row.Outcome)
			require.True(t, strings.HasPrefix(row.Key, prefixOutput+topicA+":"+makeHash(0).String()+":"))
		}
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, want)
	require.True(t, slices.IsSorted(keys))
	require.Len(t, keys, MaxTopicOutputPage+6)
	require.Equal(t, 1, fault.reads[string(beefKey(tx.TxID()))])
	require.NoError(t, db.Close())
	require.ErrorIs(t, s.ScanTopicPrimaries(t.Context(), topicA, func(TopicPrimary) error {
		t.Fatal("closed iterator visited a row")
		return nil
	}), leveldb.ErrClosed)
}

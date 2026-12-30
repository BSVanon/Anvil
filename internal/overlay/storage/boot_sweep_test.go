package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type sweepTestDB struct {
	database
	syncWrites int
	readKey    []byte
	readErr    error
}

func (d *sweepTestDB) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	if d.readErr != nil && bytes.Equal(key, d.readKey) {
		return nil, d.readErr
	}
	return d.database.Get(key, opts)
}

func (d *sweepTestDB) Write(batch *leveldb.Batch, opts *opt.WriteOptions) error {
	if opts != nil && opts.Sync {
		d.syncWrites++
	}
	return d.database.Write(batch, opts)
}

func TestBootSweepStagesGroupAndFencesOrphan(t *testing.T) {
	s, db := newStore(t)
	wrapped := &sweepTestDB{database: db}
	s.db = wrapped
	txid := makeHash(1)
	live := OwedPair{Topic: topicA, Txid: *txid}
	other := OwedPair{Topic: topicB, Txid: *txid}
	orphan := OwedPair{Topic: topicA + ":other", Txid: *txid}
	for _, pair := range []OwedPair{live, other, orphan} {
		for _, vout := range []uint32{0, 1} {
			require.NoError(t, db.Put(txidIndexKey(txid, pair.Topic, vout), nil, nil))
		}
	}
	writeSweepPrimary(t, db, live.Topic, &transaction.Outpoint{Txid: *txid}, false, nil)
	writeSweepPrimary(t, db, other.Topic, &transaction.Outpoint{Txid: *txid}, false, nil)
	var parents []byte
	for i, spender := range []*chainhash.Hash{nil, txid, makeHash(2)} {
		parent := makeOutpoint(byte(i+3), 0)
		writeSweepPrimary(t, db, live.Topic, parent, true, spender)
		parents = append(parents, parent.Bytes()...)
	}
	require.NoError(t, db.Put(txConsumedKey(txid), parents, nil))

	var candidates []UnappliedPair
	scanned, err := s.ScanUnappliedPairs(func(pair UnappliedPair) { candidates = append(candidates, pair) })
	require.NoError(t, err)
	require.Equal(t, 3, scanned)
	require.ElementsMatch(t, []UnappliedPair{
		{live, []uint32{0, 1}}, {other, []uint32{0, 1}}, {orphan, []uint32{0, 1}},
	}, candidates)
	n, err := s.StageUnappliedPairs(candidates)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, 1, wrapped.syncWrites)
	record, err := s.ReadOwed(live)
	require.NoError(t, err)
	require.True(t, record.BootSweep)
	require.Equal(t, []uint32{0}, record.Vouts)
	require.Equal(t, []*transaction.Outpoint{makeOutpoint(3, 0), makeOutpoint(4, 0)}, record.Parents)
	var direct OwedRecord
	damaged, err := s.sweepParents(live, &direct)
	require.NoError(t, err)
	require.Zero(t, damaged)
	require.Equal(t, record.Parents, direct.Parents)
	for _, pair := range []OwedPair{live, other, orphan} {
		has, err := s.HasBootDebt(pair.Topic)
		require.NoError(t, err)
		require.Equal(t, pair != orphan, has)
		staged, err := s.StageUnappliedPair(UnappliedPair{pair, []uint32{0}})
		require.NoError(t, err)
		require.False(t, staged)
	}
	scanned, err = s.ScanUnappliedPairs(func(UnappliedPair) { t.Error("pair was not fenced") })
	require.NoError(t, err)
	require.Equal(t, 3, scanned)
	require.Equal(t, 1, wrapped.syncWrites)
}

func writeSweepPrimary(t *testing.T, db *leveldb.DB, topic string, point *transaction.Outpoint, spent bool, spender *chainhash.Hash) {
	t.Helper()
	body, err := encodeRecord(&record{TxidHex: point.Txid.String(), Index: point.Index, Topic: topic, Spent: spent, SpendingTxid: spender})
	require.NoError(t, err)
	require.NoError(t, db.Put(outputKey(topic, point), body, nil))
}

func TestBootSweepCountsInvalidEmptyTopicsOnce(t *testing.T) {
	_, db := newStore(t)
	require.NoError(t, db.Put([]byte(abandonmentActiveReady), nil, nil))
	require.NoError(t, db.Put([]byte(abandonmentActive), binary.BigEndian.AppendUint64(nil, 1), nil))
	require.NoError(t, db.Put(abandonmentListKey(1), []byte(`{"topic":""}`), nil))
	require.NoError(t, db.Put(owedKey("", makeHash(1)), []byte{0xff}, nil))
	blocked := newStorage(&abandonmentTestDB{database: db, refuse: errors.New("write blocked")})
	_, _, err := blocked.ActiveAbandonmentCounts()
	require.Error(t, err)
	for range 2 {
		s := New(db)
		require.True(t, s.BeginCompletionClaim()())
		active, _, err := s.ActiveAbandonmentCounts()
		require.NoError(t, err)
		require.Zero(t, active)
		entries, err := s.Abandonments()
		require.NoError(t, err)
		require.Empty(t, entries)
		skipped, err := s.abandonmentCounter("oab:skipped")
		require.NoError(t, err)
		require.EqualValues(t, 2, skipped)
	}
}

func TestBootEmptyOwedCleanupGatesClaims(t *testing.T) {
	for _, mode := range []string{"refused_write", "invalid_counter"} {
		t.Run(mode, func(t *testing.T) {
			_, db := newStore(t)
			key := owedKey("", makeHash(1))
			require.NoError(t, db.Put(key, []byte{0xff}, nil))
			wrapped := &abandonmentTestDB{database: db}
			if mode == "refused_write" {
				wrapped.refuse = errors.New("write blocked")
			} else {
				require.NoError(t, db.Put([]byte(abandonmentSkipped), []byte{0xff}, nil))
			}
			s := newStorage(wrapped)
			if mode == "invalid_counter" {
				// Revision 3.2 resets the malformed counter in the same
				// batch that removes the unattributable owed row.
				require.True(t, s.BeginCompletionClaim()())
				skipped, err := s.abandonmentCounter(abandonmentSkipped)
				require.NoError(t, err)
				require.EqualValues(t, 1, skipped)
				entries, err := s.Abandonments()
				require.NoError(t, err)
				require.Len(t, entries, 1)
				require.Equal(t, AbandonmentBookkeepingReset, entries[0].ErrorClass)
				present, err := db.Has(key, nil)
				require.NoError(t, err)
				require.False(t, present)
				return
			}
			for _, topics := range [][]string{nil, {topicA}} {
				_, readable, current := s.BeginCompletionSnapshot(topics...)()
				require.False(t, readable)
				require.False(t, current)
				require.False(t, s.BeginCompletionClaim(topics...)())
			}
			present, err := db.Has(key, nil)
			require.NoError(t, err)
			require.True(t, present)

			require.NoError(t, db.Delete([]byte(abandonmentSkipped), nil))
			for range 2 {
				s = New(db)
				require.True(t, s.BeginCompletionClaim()())
				require.True(t, s.BeginCompletionClaim(topicA)())
				skipped, err := s.abandonmentCounter(abandonmentSkipped)
				require.NoError(t, err)
				require.EqualValues(t, 1, skipped)
				present, err := db.Has(key, nil)
				require.NoError(t, err)
				require.False(t, present)
			}
		})
	}
}

func TestBootRebuildsVersionOneAbandonmentCounts(t *testing.T) {
	_, db := newStore(t)
	require.NoError(t, db.Put([]byte(abandonmentActiveReady), []byte{1}, nil))
	require.NoError(t, db.Put([]byte(abandonmentActive), binary.BigEndian.AppendUint64(nil, 1), nil))
	require.NoError(t, db.Put([]byte(abandonmentActiveTopicPrefix+topicA), binary.BigEndian.AppendUint64(nil, 1), nil))
	require.NoError(t, db.Put(abandonmentListKey(1), []byte(`{"topic":""}`), nil))
	for range 2 {
		s := New(db)
		active, counts, err := s.ActiveAbandonmentCounts(topicA)
		require.NoError(t, err)
		require.Zero(t, active)
		require.Zero(t, counts[topicA])
		skipped, err := s.abandonmentCounter(abandonmentSkipped)
		require.NoError(t, err)
		require.EqualValues(t, 1, skipped)
	}
}

func TestBootSweepRetriesParentReadError(t *testing.T) {
	_, db := newStore(t)
	parent := makeOutpoint(3, 0)
	parentKey := outputKey(topicA, parent)
	readErr := errors.New("parent read failed")
	wrapped := &sweepTestDB{database: db, readKey: parentKey, readErr: readErr}
	s := newStorage(wrapped)
	require.NoError(t, db.Put(parentKey, []byte{0xff}, nil))
	var candidates []UnappliedPair
	for _, tag := range []byte{1, 2} {
		child := makeOutpoint(tag, 0)
		writeSweepPrimary(t, db, topicA, child, false, nil)
		require.NoError(t, db.Put(txidIndexKey(&child.Txid, topicA, 0), nil, nil))
		require.NoError(t, db.Put(txConsumedKey(&child.Txid), parent.Bytes(), nil))
		candidates = append(candidates, UnappliedPair{OwedPair{Topic: topicA, Txid: child.Txid}, []uint32{0}})
	}
	_, err := s.StageUnappliedPairs(candidates)
	require.ErrorIs(t, err, readErr)
	for _, candidate := range candidates {
		_, err := s.StageUnappliedPair(candidate)
		require.ErrorIs(t, err, readErr)
	}
	require.Zero(t, wrapped.syncWrites)

	s = NewForBoot(db)
	var retry []UnappliedPair
	_, err = s.ScanUnappliedPairs(func(candidate UnappliedPair) { retry = append(retry, candidate) })
	require.NoError(t, err)
	require.ElementsMatch(t, candidates, retry)
	staged, err := s.StageUnappliedPairs(retry)
	require.NoError(t, err)
	require.Equal(t, 2, staged)
	lifetime, err := s.AbandonmentCount(topicA)
	require.NoError(t, err)
	require.Equal(t, 2, lifetime)
	active, topics, err := s.ActiveAbandonmentCounts(topicA)
	require.NoError(t, err)
	require.Equal(t, 2, active)
	require.Equal(t, 2, topics[topicA])
}

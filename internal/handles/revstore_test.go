package handles

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/storage"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type revTestDB struct {
	*leveldb.DB
	beforeWrite  func(*leveldb.Batch, *opt.WriteOptions) error
	reads, steps int
}

func revDB(t *testing.T) *revTestDB {
	t.Helper()
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return &revTestDB{DB: db}
}

func (d *revTestDB) Write(b *leveldb.Batch, o *opt.WriteOptions) error {
	if d.beforeWrite != nil {
		if err := d.beforeWrite(b, o); err != nil {
			return err
		}
	}
	return d.DB.Write(b, o)
}

func (d *revTestDB) Get(key []byte, o *opt.ReadOptions) ([]byte, error) {
	d.reads++
	return d.DB.Get(key, o)
}

type revCountIterator struct {
	iterator.Iterator
	count *int
}

func (i revCountIterator) Next() bool {
	(*i.count)++
	return i.Iterator.Next()
}

func (d *revTestDB) NewIterator(r *util.Range, o *opt.ReadOptions) iterator.Iterator {
	return revCountIterator{d.DB.NewIterator(r, o), &d.steps}
}

func openRevTest(t *testing.T, db RevocationDB) *RevocationStore {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	s := OpenRevocationStore(ctx, db)
	t.Cleanup(func() { cancel(); <-s.cleanupDone })
	return s
}

func revPoint(i int) transaction.Outpoint { return transaction.Outpoint{Index: uint32(i)} }

func blockEntry(f *evidenceFixture, seq uint64) revEntry {
	return revEntry{Seq: seq, Bindings: []spendBinding{{30, f.header.BlockHash(), f.tx.TxID().String(), 2}}}
}

func seedRev(b *leveldb.Batch, gen uint32, i int, e revEntry) {
	key := revPoint(i).String()
	raw, _ := json.Marshal(&e)
	b.Put([]byte(revPrefix(gen)+"rev:"+key), raw)
	b.Put(ordKey(revPrefix(gen), e.Seq), []byte(key))
}

func revRead(t *testing.T, db RevocationSnapshot, store *RevocationStore, i int) revEntry {
	t.Helper()
	e, err := readRevEntry(db, store.prefix, revPoint(i).String())
	require.NoError(t, err)
	return e
}

func TestRevStoreD1Open(t *testing.T) {
	for _, name := range []string{"fresh", "warm", "under", "over", "dangling_ord", "dangling_rev", "bad_entry", "bad_version", "bad_meta", "missing_meta", "second_failure", "gen_exhausted", "seq_exhausted"} {
		t.Run(name, func(t *testing.T) {
			d, f := revDB(t), newEvidenceFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			cancel() // Retain the old generation for the recovery checks.
			var meta revMeta
			meta.Version = 1
			b := new(leveldb.Batch)
			e := blockEntry(f, 1)
			switch name {
			case "fresh":
				s := OpenRevocationStore(ctx, d)
				require.False(t, s.cold.Load())
				require.Equal(t, revPrefix(0), s.prefix)
				return
			case "bad_version":
				meta.Version = 9
			case "gen_exhausted":
				meta.Active = ^uint32(0)
			case "seq_exhausted":
				e.Seq = revSeqEnd
			case "second_failure":
				meta.Active, meta.Old = 1, new(uint32)
			}
			putRevMeta(b, meta)
			seedRev(b, meta.Active, 0, e)
			prefix := revPrefix(meta.Active)
			switch name {
			case "under":
				b.Delete(ordKey(prefix, 1))
			case "over":
				b.Put(ordKey(prefix, 2), []byte(revPoint(0).String()))
			case "dangling_ord", "second_failure":
				b.Delete([]byte(prefix + "rev:" + revPoint(0).String()))
			case "dangling_rev":
				b.Put([]byte(prefix+"rev:"+revPoint(1).String()), []byte("{}"))
			case "bad_entry":
				b.Put([]byte(prefix+"rev:"+revPoint(0).String()), []byte("{}"))
			case "bad_meta":
				b.Put([]byte(revMetaKey), []byte("{"))
			case "missing_meta":
				b.Delete([]byte(revMetaKey))
			}
			require.NoError(t, d.Write(b, nil))
			writes := 0
			d.beforeWrite = func(batch *leveldb.Batch, o *opt.WriteOptions) error {
				writes++
				require.True(t, o.Sync)
				require.Equal(t, 1, batch.Len())
				return nil
			}
			s := OpenRevocationStore(ctx, d)
			<-s.cleanupDone
			if name == "warm" {
				require.False(t, s.cold.Load())
				require.EqualValues(t, 2, s.next)
				require.Zero(t, writes)
				return
			}
			if name == "second_failure" || name == "gen_exhausted" || name == "seq_exhausted" {
				require.True(t, s.cold.Load())
				require.Zero(t, writes)
			} else {
				require.Equal(t, 1, writes)
				require.Equal(t, revPrefix(1), s.prefix)
				require.False(t, s.cold.Load())
			}
			assertRevFallback(t, f, s)
		})
	}

	for _, extraOrd := range []bool{true, false} {
		name, steps := "bounded_rev", 2*revCap+2
		if extraOrd {
			name, steps = "bounded_ord", revCap+1
		}
		t.Run(name, func(t *testing.T) {
			d, f := revDB(t), newEvidenceFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			b := new(leveldb.Batch)
			putRevMeta(b, revMeta{Version: 1})
			for i := range revCap + 2 {
				seedRev(b, 0, i, blockEntry(f, uint64(i+1)))
				if !extraOrd && i >= revCap {
					b.Delete(ordKey(revPrefix(0), uint64(i+1)))
				}
			}
			require.NoError(t, d.Write(b, nil))
			s := OpenRevocationStore(ctx, d)
			<-s.cleanupDone
			require.Equal(t, revPrefix(1), s.prefix)
			require.Equal(t, revCap+1, d.reads) // includes meta
			require.Equal(t, steps, d.steps)
			assertRevFallback(t, f, s)
		})
	}
}

func TestRevStoreD1Cleanup(t *testing.T) {
	d, f := revDB(t), newEvidenceFixture(t)
	b := new(leveldb.Batch)
	putRevMeta(b, revMeta{Version: 1})
	for i := range 600 {
		seedRev(b, 0, i, blockEntry(f, uint64(i+1)))
	}
	b.Delete(ordKey(revPrefix(0), 1))
	require.NoError(t, d.Write(b, nil))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := OpenRevocationStore(ctx, d) // Stop immediately after the synced switch.
	<-s.cleanupDone
	require.Equal(t, revPrefix(1), s.prefix)

	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	var batches []int
	var times []time.Time
	d.beforeWrite = func(b *leveldb.Batch, o *opt.WriteOptions) error {
		require.False(t, o.Sync)
		batches = append(batches, b.Len())
		cancel() // A second restart after one cleanup batch.
		return nil
	}
	s = OpenRevocationStore(ctx, d)
	<-s.cleanupDone
	require.False(t, s.cold.Load())
	require.Equal(t, revPrefix(1), s.prefix)
	require.Equal(t, []int{512}, batches)

	d.beforeWrite = func(b *leveldb.Batch, o *opt.WriteOptions) error {
		batches = append(batches, b.Len())
		times = append(times, time.Now())
		require.Equal(t, len(times) == 3, o.Sync)
		return nil
	}
	s = openRevTest(t, d)
	<-s.cleanupDone
	require.Equal(t, []int{512, 512, 175, 1}, batches)
	for i := 1; i < len(times); i++ {
		require.GreaterOrEqual(t, times[i].Sub(times[i-1]), 100*time.Millisecond)
	}
	meta, err := d.Get([]byte(revMetaKey), nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"v":1,"active":1,"old":null}`, string(meta))
}

func TestRevStoreD3Eviction(t *testing.T) {
	d, f := revDB(t), newEvidenceFixture(t)
	f.tip.Height = 175
	b := new(leveldb.Batch)
	putRevMeta(b, revMeta{Version: 1})
	for i := range revCap {
		e := blockEntry(f, uint64(i+1))
		switch i {
		case 0:
			e.Dispute = &revMark{Hash: f.tip.Hash}
		case 1:
			e.Overflow = true
		case 2:
			e.Bindings[0].Height++ // Exactly 144 deep.
		case 65:
			// The next settled entry is beyond the refusal scan.
		default:
			if i != 3 {
				e.Overflow = true
			}
		}
		seedRev(b, 0, i, e)
	}
	require.NoError(t, d.Write(b, nil))
	s := openRevTest(t, d)
	fact := revSpend(t, f, s, revCap)
	require.False(t, fact.noStore)
	for _, i := range []int{0, 1, 2, 65, revCap} {
		require.NotZero(t, revRead(t, d, s, i).Seq)
	}
	require.Zero(t, revRead(t, d, s, 3).Seq)

	f.watch.regular = f.spent()
	f.watch.regular.result.Cached = true
	fact, walks := revRecheck(t, f, s, 3)
	require.Equal(t, revocationBlockSpend, fact.kind)
	require.Equal(t, []bool{false}, f.watch.calls)
	require.Zero(t, walks)
	require.True(t, fact.noStore)
	require.EqualValues(t, 1, s.refusals.Load())
	s = openRevTest(t, d)
	f.watch.regular.result.Cached = false
	fact, walks = revRecheck(t, f, s, 3)
	require.Equal(t, revocationBlockSpend, fact.kind)
	require.Equal(t, 1, walks)
	require.True(t, fact.noStore)
	fallbackAt(t, f, s, 3)
}

func TestRevStoreD4CAS(t *testing.T) {
	d, f := revDB(t), newEvidenceFixture(t)
	s := openRevTest(t, d)
	k := revPoint(0).String()
	results := make(chan revWrite, 2)
	for range 2 {
		go func() { results <- s.update(k, blockEntry(f, 0), true, f.tip, f.reader.headers) }()
	}
	require.ElementsMatch(t, []revWrite{revWritten, revSkipped}, []revWrite{<-results, <-results})
	stale := revRead(t, d, s, 0)
	f.tip.Height = 175
	s.count = revCap // Exercise eviction with the single settled fixture.
	chain := f.reader.headers
	require.Equal(t, revWritten, s.update(revPoint(1).String(), blockEntry(f, 0), true, f.tip, chain))
	require.Zero(t, revRead(t, d, s, 0).Seq)
	assertRevFallback(t, f, s)
	require.Equal(t, revWritten, s.update(k, blockEntry(f, 0), true, f.tip, chain))
	current := revRead(t, d, s, 0)
	require.Greater(t, current.Seq, stale.Seq)
	require.Equal(t, revSkipped, s.update(k, stale, false, f.tip, chain))
	require.Equal(t, current, revRead(t, d, s, 0))
}

func revRecheck(t *testing.T, f *evidenceFixture, s *RevocationStore, i int) (revocationFact, int) {
	t.Helper()
	f.watch.calls = nil
	f.reader.store = s
	watch := &revWalkingWatcher{evidenceWatcher: f.watch}
	f.reader.watcher = watch
	snap, err := s.db.(*revTestDB).GetSnapshot()
	require.NoError(t, err)
	defer snap.Release()
	fact, reason := f.reader.evidence(t.Context(), revEvidenceSnapshot{Snapshot: snap}, revPoint(i), f.tip, time.Second, false)
	require.Empty(t, reason)
	return fact, watch.walks
}

// The fake watcher's regular path serves retained answers without a provider
// walk. The fresh path always calls the scripted provider.
type revWalkingWatcher struct {
	*evidenceWatcher
	walks int
}

func (w *revWalkingWatcher) CheckDetailed(ctx context.Context, key string) (spendwatch.DetailedResult, error) {
	if !w.regular.result.Cached {
		w.walks++
	}
	return w.evidenceWatcher.CheckDetailed(ctx, key)
}

func (w *revWalkingWatcher) CheckDetailedFresh(ctx context.Context, key string) (spendwatch.DetailedResult, error) {
	w.walks++
	return w.evidenceWatcher.CheckDetailedFresh(ctx, key)
}

func revSpend(t *testing.T, f *evidenceFixture, s *RevocationStore, i int) revocationFact {
	t.Helper()
	f.watch.regular = f.spent()
	fact, _ := revRecheck(t, f, s, i)
	require.Equal(t, revocationBlockSpend, fact.kind)
	return fact
}

func assertRevFallback(t *testing.T, f *evidenceFixture, s *RevocationStore) {
	t.Helper()
	fallbackAt(t, f, s, 0)
}

func fallbackAt(t *testing.T, f *evidenceFixture, s *RevocationStore, i int) {
	t.Helper()
	f.watch.regular = f.unspent()
	fact, _ := revRecheck(t, f, s, i)
	require.Equal(t, revocationUnspent, fact.kind)
	require.Equal(t, []bool{false}, f.watch.calls)
	f.watch.regular.result.ProvidersAgreeing = 1
	fact, _ = revRecheck(t, f, s, i)
	require.Equal(t, revocationUnknown, fact.kind)
	require.Equal(t, []bool{false}, f.watch.calls)
}

type revEvidenceSnapshot struct {
	DecisionSnapshot
	*leveldb.Snapshot
}

func (s revEvidenceSnapshot) Release() {
	s.Snapshot.Release()
	if s.DecisionSnapshot != nil {
		s.DecisionSnapshot.Release()
	}
}

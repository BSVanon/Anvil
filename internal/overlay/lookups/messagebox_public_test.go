package lookups

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type f3Store struct {
	*storage.Storage
	commit func(storage.TopicRevision, *leveldb.Batch) (bool, error)
}

func (s *f3Store) CommitIfRevision(_ string, rev storage.TopicRevision, batch *leveldb.Batch) (bool, error) {
	if s.commit != nil {
		return s.commit(rev, batch)
	}
	return s.Storage.CommitIfRevision(mbTopic, rev, batch)
}

type f3Fixture struct {
	*MessageBoxLookupService
	idx   *mbPublicIndex
	store *f3Store
}

func newF3Fixture(t *testing.T) f3Fixture {
	s := newMessageBoxLookup(t)
	store := &f3Store{Storage: storage.New(s.db)}
	idx := newMBPublicIndex(s.db, store)
	s.publicIndex.Store(idx)
	return f3Fixture{s, idx, store}
}

func (f f3Fixture) engineAdmit(t *testing.T, tx *transaction.Transaction, protected bool) {
	t.Helper()
	ctx := t.Context()
	if protected {
		ctx = provenance.WithIngress(ctx, provenance.IngressMember)
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	require.NoError(t, f.store.InsertOutputs(ctx, mbTopic, tx.TxID(), []uint32{0}, nil, beef, nil))
}

func (f f3Fixture) pair(t *testing.T, op *transaction.Outpoint) []byte {
	t.Helper()
	key, err := f.db.Get(itemKey(mbPublicReverse, &op.Txid, op.Index), nil)
	require.NoError(t, err)
	require.True(t, publicKeyFor(key, op))
	body, err := f.db.Get(key, nil)
	require.NoError(t, err)
	require.Contains(t, string(body), "https://public.example")
	return key
}

func (f f3Fixture) read(t *testing.T, identity string) (PublicAdvertPage, error) {
	t.Helper()
	snap, err := f.db.GetSnapshot()
	require.NoError(t, err)
	defer snap.Release()
	guard := f3Snapshot{mbPublicSnapshot: snap, get: func(key []byte) error {
		if bytes.HasPrefix(key, []byte(mbItemPrefix)) {
			err := errors.New("public reader accessed the legacy primary prefix")
			t.Error(err)
			return err
		}
		return nil
	}}
	return f.PublicAdvertsAt(guard, identity, 32, 256, 1024)
}

type f3Snapshot struct {
	mbPublicSnapshot
	get func([]byte) error
}

func (s f3Snapshot) Get(key []byte, ro *opt.ReadOptions) ([]byte, error) {
	if err := s.get(key); err != nil {
		return nil, err
	}
	return s.mbPublicSnapshot.Get(key, ro)
}

func (s f3Snapshot) Has(key []byte, ro *opt.ReadOptions) (bool, error) {
	if err := s.get(key); err != nil {
		return false, err
	}
	return s.mbPublicSnapshot.Has(key, ro)
}

func (s f3Snapshot) NewIterator(r *util.Range, ro *opt.ReadOptions) iterator.Iterator {
	items := util.BytesPrefix([]byte(mbItemPrefix))
	if r == nil || ((r.Limit == nil || bytes.Compare(r.Limit, items.Start) > 0) &&
		bytes.Compare(r.Start, items.Limit) < 0) {
		if err := s.get(items.Start); err != nil {
			return iterator.NewEmptyIterator(err)
		}
	}
	return s.mbPublicSnapshot.NewIterator(r, ro)
}

func TestF3MessageBoxAdmissionAndRemoval(t *testing.T) {
	f := newF3Fixture(t)
	identity := mbIdentity(t)
	private := mbBuildTx(t, identity, "https://private.example")
	f.engineAdmit(t, private, true)
	require.NoError(t, f.OutputAdmittedByTopic(t.Context(), mbPayload(t, f.MessageBoxLookupService, private, 0)))
	require.ErrorIs(t, f.dbHasError(itemKey(mbPublicReverse, private.TxID(), 0)), leveldb.ErrNotFound)
	iter := f.db.NewIterator(util.BytesPrefix([]byte(mbPublicPrefix)), nil)
	require.False(t, iter.Next())
	iter.Release()
	require.NoError(t, iter.Error())
	for _, mode := range []string{"spent", "not retained", "evicted", "undecodable"} {
		t.Run(mode, func(t *testing.T) {
			tx := mbBuildTx(t, identity, "https://public.example")
			f.engineAdmit(t, tx, false)
			require.NoError(t, f.OutputAdmittedByTopic(t.Context(), mbPayload(t, f.MessageBoxLookupService, tx, 0)))
			op := &transaction.Outpoint{Txid: *tx.TxID()}
			key := f.pair(t, op)
			if mode == "undecodable" {
				require.NoError(t, f.db.Put(itemKey(mbItemPrefix, tx.TxID(), 0), []byte("{"), nil))
			}
			switch mode {
			case "spent":
				require.NoError(t, f.OutputSpent(t.Context(), &engine.OutputSpent{Topic: mbTopic, Outpoint: op}))
			case "not retained":
				require.NoError(t, f.OutputNoLongerRetainedInHistory(t.Context(), op, mbTopic))
			default:
				require.NoError(t, f.OutputEvicted(t.Context(), op))
			}
			require.ErrorIs(t, f.dbHasError(key), leveldb.ErrNotFound)
			require.ErrorIs(t, f.dbHasError(itemKey(mbPublicReverse, tx.TxID(), 0)), leveldb.ErrNotFound)
		})
	}
	require.Zero(t, f.PublicAdvertIndexFailures())
}

func (f f3Fixture) dbHasError(key []byte) error {
	_, err := f.db.Get(key, nil)
	return err
}

func TestF3MessageBoxAuxiliaryFaults(t *testing.T) {
	for _, kind := range []string{"get", "write", "refused", "remove-write"} {
		t.Run(kind, func(t *testing.T) {
			f := newF3Fixture(t)
			require.NoError(t, f.idx.rebuild(t.Context()))
			fault := errors.New("injected auxiliary fault")
			tx := mbBuildTx(t, mbIdentity(t), "https://public.example")
			f.engineAdmit(t, tx, false)
			payload := mbPayload(t, f.MessageBoxLookupService, tx, 0)
			if kind == "remove-write" {
				require.NoError(t, f.OutputAdmittedByTopic(t.Context(), payload))
				f.idx.write = func(*leveldb.Batch, *opt.WriteOptions) error { return fault }
				require.NoError(t, f.OutputEvicted(t.Context(), &transaction.Outpoint{Txid: *tx.TxID()}))
			} else {
				attempts := 0
				f.store.commit = func(storage.TopicRevision, *leveldb.Batch) (bool, error) {
					attempts++
					if kind == "refused" {
						return false, nil
					}
					return false, fault
				}
				open := f.idx.snapshot
				if kind == "get" {
					f.idx.snapshot = func() (mbPublicSnapshot, error) {
						snap, err := open()
						return f3Snapshot{snap, func(key []byte) error {
							if bytes.HasPrefix(key, []byte(mbItemPrefix)) {
								return fault
							}
							return nil
						}}, err
					}
				}
				require.Error(t, f.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{Topic: mbTopic}))
				require.Zero(t, f.PublicAdvertIndexFailures())
				require.NoError(t, f.OutputAdmittedByTopic(t.Context(), payload))
				if kind == "refused" {
					require.Equal(t, 3, attempts)
				}
			}
			require.EqualValues(t, 1, f.PublicAdvertIndexFailures())
			select {
			case <-f.idx.wake:
			default:
				t.Fatal("repair was not scheduled")
			}
			_, err := f.read(t, "")
			require.ErrorIs(t, err, ErrPublicAdvertIndexNotReady)
		})
	}
}

func TestF3MessageBoxDelayedAdmission(t *testing.T) {
	for _, during := range []bool{false, true} {
		f := newF3Fixture(t)
		tx := mbBuildTx(t, mbIdentity(t), "https://public.example")
		f.engineAdmit(t, tx, !during)
		op := &transaction.Outpoint{Txid: *tx.TxID()}
		remove := func() { require.NoError(t, f.store.DeleteOutput(t.Context(), op, mbTopic)) }
		tried := false
		if during {
			f.store.commit = func(rev storage.TopicRevision, batch *leveldb.Batch) (bool, error) {
				require.False(t, tried)
				remove()
				tried = true
				ok, err := f.store.Storage.CommitIfRevision(mbTopic, rev, batch)
				require.False(t, ok)
				return ok, err
			}
		} else {
			remove()
		}
		require.NoError(t, f.OutputAdmittedByTopic(t.Context(), mbPayload(t, f.MessageBoxLookupService, tx, 0)))
		require.Equal(t, during, tried)
		require.ErrorIs(t, f.dbHasError(itemKey(mbPublicReverse, tx.TxID(), 0)), leveldb.ErrNotFound)
		require.Zero(t, f.PublicAdvertIndexFailures())
	}
}

func f3Seed(t *testing.T, f f3Fixture, n int, identity string, at int64, flags string) []byte {
	t.Helper()
	var op transaction.Outpoint
	binary.BigEndian.PutUint64(op.Txid[24:], uint64(n))
	mb := mbIndexKey(identity, at, &op.Txid, 0)
	key := append([]byte(mbPublicPrefix), mb[len(mbIDPrefix):]...)
	batch := new(leveldb.Batch)
	if strings.Contains(flags, "e") {
		body := []byte(`{"topic":"` + mbTopic + `","txid":"` + op.Txid.String() + `","index":0}`)
		if strings.Contains(flags, "x") {
			body = []byte("{")
		}
		batch.Put(itemKey("ovl3:"+mbTopic+":", &op.Txid, 0), body)
	}
	if strings.Contains(flags, "p") {
		batch.Put(itemKey("prot3:"+mbTopic+":", &op.Txid, 0), nil)
	}
	if strings.Contains(flags, "i") {
		body, err := json.Marshal(messageboxRecord{IdentityKey: identity, AdmittedAt: at, Host: "https://public.example"})
		require.NoError(t, err)
		if strings.Contains(flags, "x") {
			body = []byte("{")
		}
		batch.Put(itemKey(mbItemPrefix, &op.Txid, 0), body)
	}
	if strings.Contains(flags, "f") {
		batch.Put(key, []byte(`{"host":"https://public.example"}`))
	}
	if strings.Contains(flags, "r") {
		batch.Put(itemKey(mbPublicReverse, &op.Txid, 0), key)
	}
	require.NoError(t, f.db.Write(batch, nil))
	return key
}

func TestF3MessageBoxRebuildRepairsDrift(t *testing.T) {
	f := newF3Fixture(t)
	require.NoError(t, f.idx.rebuild(t.Context()))
	identity := hex.EncodeToString(mbIdentity(t))
	f3Seed(t, f, 400, identity, 1, "eif")
	f3Seed(t, f, 401, identity, 2, "ei")
	damagedPrivate := f3Seed(t, f, 402, identity, 3, "eipxfr")
	f3Seed(t, f, 403, identity, 4, "r")
	f3Seed(t, f, 1, identity, 10, "fr")
	for n := 2; n <= 257; n++ {
		f3Seed(t, f, n, identity, 10, "f")
	}
	page, err := f.read(t, identity)
	require.NoError(t, err)
	require.True(t, page.Truncated)
	op, ok := publicOutpoint(f3Seed(t, f, 257, identity, 10, "i"))
	require.True(t, ok)
	require.NoError(t, f.OutputEvicted(t.Context(), op))
	_, err = f.read(t, identity)
	require.ErrorIs(t, err, ErrPublicAdvertIndexNotReady)
	require.NoError(t, f.idx.rebuild(t.Context()))
	page, err = f.read(t, identity)
	require.NoError(t, err)
	require.False(t, page.Truncated)
	require.Len(t, page.Adverts, 2)
	for _, advert := range page.Adverts {
		f.pair(t, advert.Outpoint)
	}
	require.ErrorIs(t, f.dbHasError(damagedPrivate), leveldb.ErrNotFound)
	for _, prefix := range []string{mbPublicPrefix, mbPublicReverse} {
		iter := f.db.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
		n := 0
		for iter.Next() {
			n++
		}
		iter.Release()
		require.NoError(t, iter.Error())
		require.Equal(t, 2, n)
	}
	require.EqualValues(t, 1, f.PublicAdvertIndexFailures())
}

func TestF3MessageBoxReadBounds(t *testing.T) {
	f := newF3Fixture(t)
	identity := hex.EncodeToString(mbIdentity(t))
	f3Seed(t, f, 1, identity, 1, "ei")
	for n := 2; n <= 301; n++ {
		f3Seed(t, f, n, identity, 3, "eipx")
	}
	_, err := f.read(t, identity)
	require.ErrorIs(t, err, ErrPublicAdvertIndexNotReady)
	require.NoError(t, f.idx.rebuild(t.Context()))
	wantPublic := func() {
		page, err := f.read(t, identity)
		require.NoError(t, err)
		require.False(t, page.Truncated)
		require.Len(t, page.Adverts, 1)
		require.Equal(t, "https://public.example", page.Adverts[0].Host)
	}
	wantPublic()
	for n := 2; n <= 1025; n++ {
		f3Seed(t, f, n, identity, 3, "epxf")
	}
	for n := 2000; n < 2256; n++ {
		f3Seed(t, f, n, identity, 2, "f")
	}
	wantPublic()
	extra := f3Seed(t, f, 1026, identity, 3, "epxf")
	_, err = f.read(t, identity)
	require.ErrorIs(t, err, ErrPublicAdvertIndexInconsistent)
	require.NoError(t, f.db.Delete(extra, nil))
	hidden := f3Seed(t, f, 2256, identity, 2, "f")
	page, err := f.read(t, identity)
	require.NoError(t, err)
	require.True(t, page.Truncated)
	require.Empty(t, page.Adverts)
	require.NoError(t, f.db.Delete(hidden, nil))
	f3Seed(t, f, 1, identity, 1, "ex")
	_, err = f.read(t, identity)
	require.ErrorIs(t, err, storage.ErrUnreadableOutput)
	for n := 1; n <= 33; n++ {
		f3Seed(t, f, n+3000, "other", int64(n), "ef")
	}
	page, err = f.read(t, "OTHER")
	require.NoError(t, err)
	require.Len(t, page.Adverts, 32)
	first, _ := publicOutpoint(f3Seed(t, f, 3033, "other", 33, ""))
	require.Equal(t, first, page.Adverts[0].Outpoint)
	require.NoError(t, f.db.Put([]byte(mbPublicMarker), []byte("different"), nil))
	_, err = f.read(t, identity)
	require.ErrorIs(t, err, ErrPublicAdvertIndexNotReady)
	require.Equal(t, []byte("different"), f3Get(t, f.db, []byte(mbPublicMarker)))
}

func f3Get(t *testing.T, db *leveldb.DB, key []byte) []byte {
	t.Helper()
	body, err := db.Get(key, nil)
	require.NoError(t, err)
	return body
}

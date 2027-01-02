package lookups

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type f3ScanView struct {
	mbPublicSnapshot
	beforeScan func(*util.Range)
}

func (s f3ScanView) NewIterator(r *util.Range, ro *opt.ReadOptions) iterator.Iterator {
	s.beforeScan(r)
	return s.mbPublicSnapshot.NewIterator(r, ro)
}

func TestF3MessageBoxMarkerFence(t *testing.T) {
	f := newF3Fixture(t)
	require.NoError(t, f.idx.rebuild(t.Context()))
	previous, err := f.db.GetSnapshot()
	require.NoError(t, err)
	t.Cleanup(previous.Release)
	oldMarker := f3Get(t, f.db, []byte(mbPublicMarker))
	fault := errors.New("failed public marker write")
	f.idx.maintain(func() error { return fault })
	open := f.idx.snapshot
	first := true
	f.idx.snapshot = func() (mbPublicSnapshot, error) {
		snap, err := open()
		if !first || err != nil {
			return snap, err
		}
		first = false
		return f3ScanView{snap, func(*util.Range) {
			// A callback invalidates the generation after the pass opened.
			f.idx.maintain(func() error { return fault })
		}}, nil
	}
	require.ErrorIs(t, f.idx.rebuild(t.Context()), errMBGenerationChanged)
	f.store.commit = func(rev storage.TopicRevision, batch *leveldb.Batch) (bool, error) {
		require.Contains(t, string(batch.Dump()), mbPublicMarker)
		return false, fault
	}
	require.ErrorIs(t, f.idx.rebuild(t.Context()), fault)
	require.Equal(t, oldMarker, f3Get(t, f.db, []byte(mbPublicMarker)))
	_, err = f.PublicAdvertsAt(previous, "", 32, 256, 1024)
	require.ErrorIs(t, err, ErrPublicAdvertIndexNotReady)
	_, err = f.read(t, "")
	require.ErrorIs(t, err, ErrPublicAdvertIndexNotReady)
	f.store.commit = nil
	require.NoError(t, f.idx.rebuild(t.Context()))
	_, err = f.read(t, "")
	require.NoError(t, err)
	_, err = f.PublicAdvertsAt(previous, "", 32, 256, 1024)
	require.ErrorIs(t, err, ErrPublicAdvertIndexNotReady)
}

func TestF3MessageBoxRebuildUnderMutation(t *testing.T) {
	f := newF3Fixture(t)
	for n := 1; n <= 300; n++ {
		f3Seed(t, f, n, "a", int64(n), "ei")
	}
	pinned := true
	open := f.idx.snapshot
	turns, refused, admissions := 0, 0, 0
	var mutating bool
	f.idx.snapshot = func() (mbPublicSnapshot, error) {
		snap, err := open()
		if err != nil || !pinned {
			return snap, err
		}
		pinned = false
		return f3ScanView{snap, func(scan *util.Range) {
			if bytes.HasPrefix(scan.Start, []byte(mbItemPrefix)) {
				turns++
				mutating = true
				tx := mbBuildTx(t, mbIdentity(t), "https://public.example")
				f.engineAdmit(t, tx, false)
				payload := mbPayload(t, f.MessageBoxLookupService, tx, 0)
				done := make(chan error, 1)
				go func() { done <- f.OutputAdmittedByTopic(t.Context(), payload) }()
				require.NoError(t, <-done)
				f.pair(t, &transaction.Outpoint{Txid: *tx.TxID()})
				admissions++
				mutating = false
			}
		}}, nil
	}
	f.store.commit = func(rev storage.TopicRevision, batch *leveldb.Batch) (bool, error) {
		if mutating {
			return f.store.Storage.CommitIfRevision(mbTopic, rev, batch)
		}
		require.LessOrEqual(t, batch.Len(), 2*128)
		require.ErrorIs(t, f.dbHasError([]byte(mbPublicMarker)), leveldb.ErrNotFound)
		// Force a real revision conflict on every page and marker attempt.
		tx := mbBuildTx(t, []byte{2}, "https://public.example")
		f.engineAdmit(t, tx, false)
		ok, err := f.store.Storage.CommitIfRevision(mbTopic, rev, batch)
		require.False(t, ok)
		require.NoError(t, err)
		refused++
		return ok, err
	}
	require.NoError(t, f.idx.rebuild(t.Context()))
	require.Equal(t, 4, turns)
	require.Equal(t, 4, admissions)
	require.Equal(t, 12, refused) // Three attempts for each of three pages and the marker.
	_, err := f.read(t, "")
	require.NoError(t, err)
	require.Zero(t, f.PublicAdvertIndexFailures())
}

func TestF3MessageBoxRebuildDrainsExhaustedAdmissions(t *testing.T) {
	for _, name := range []string{"point_repair", "overflow"} {
		t.Run(name, func(t *testing.T) {
			f := newF3Fixture(t)
			for n := 1; n <= 300; n++ {
				f3Seed(t, f, n, "a", int64(n), "ei")
			}
			burst, maxPasses := 1, 1
			if name == "overflow" {
				burst, maxPasses = mbPublicPageSize+1, 2
			}
			identity := mbIdentity(t)
			admission := mbBuildTx(t, identity, "https://public.example")
			bump := mbBuildTx(t, identity, "https://conflict.example")
			var active [][]byte
			refused := 0
			f.store.commit = func(rev storage.TopicRevision, batch *leveldb.Batch) (bool, error) {
				dump := batch.Dump()
				if slices.ContainsFunc(active, func(key []byte) bool { return bytes.Contains(dump, key) }) {
					bump.LockTime++
					beef, err := transaction.NewBeefFromTransaction(bump)
					if err != nil {
						return false, err
					}
					if err := f.store.InsertOutputs(t.Context(), mbTopic, bump.TxID(), []uint32{0}, nil, beef, nil); err != nil {
						return false, err
					}
					refused++
				}
				return f.store.Storage.CommitIfRevision(mbTopic, rev, batch)
			}
			var admitted []transaction.Outpoint
			var admissionDone <-chan error
			waitAdmissions := func() {
				if admissionDone != nil {
					require.NoError(t, <-admissionDone)
					admissionDone, active = nil, nil
				}
			}
			open := f.idx.snapshot
			passes, scans := 0, 0
			f.idx.snapshot = func() (mbPublicSnapshot, error) {
				snap, err := open()
				if err != nil {
					return nil, err
				}
				return f3ScanView{snap, func(scan *util.Range) {
					scans++
					if !bytes.HasPrefix(scan.Start, []byte(mbItemPrefix)) {
						return
					}
					waitAdmissions()
					if bytes.Equal(scan.Start, []byte(mbItemPrefix)) {
						passes++
						return
					}
					if len(admitted) == passes*burst {
						return
					}
					// Run the next rebuild page and callbacks concurrently. Join
					// before scanning another page, even if the turn was refused.
					var payloads []*engine.OutputAdmittedByTopic
					for range burst {
						admission.LockTime++
						f.engineAdmit(t, admission, false)
						op := transaction.Outpoint{Txid: *admission.TxID()}
						payloads = append(payloads, mbPayload(t, f.MessageBoxLookupService, admission, 0))
						active = append(active, itemKey(mbPublicReverse, &op.Txid, op.Index))
						admitted = append(admitted, op)
					}
					done := make(chan error, 1)
					admissionDone = done
					go func() {
						for _, payload := range payloads {
							if err := f.OutputAdmittedByTopic(t.Context(), payload); err != nil {
								done <- err
								return
							}
						}
						done <- nil
					}()
				}}, nil
			}
			var err error
			for range maxPasses {
				err = f.idx.rebuild(t.Context())
				waitAdmissions()
				if !errors.Is(err, errMBGenerationChanged) {
					break
				}
			}
			require.NoError(t, err)
			require.Equal(t, maxPasses, passes)
			require.LessOrEqual(t, scans, 6+13*(maxPasses-1))
			require.Equal(t, passes*burst, len(admitted))
			require.Equal(t, mbRevisionAttempts*len(admitted), refused)
			for _, op := range admitted {
				f.pair(t, &op)
			}
			page, err := f.read(t, "a")
			require.NoError(t, err)
			require.Len(t, page.Adverts, 32)
			rows := f.db.NewIterator(util.BytesPrefix([]byte(mbPublicPrefix)), nil)
			defer rows.Release()
			total := 0
			for rows.Next() {
				total++
			}
			require.NoError(t, rows.Error())
			require.Equal(t, 300+len(admitted), total)
		})
	}
}

func TestF3MessageBoxWorkerOutsideLegacyLock(t *testing.T) {
	f := newF3Fixture(t)
	tx := mbBuildTx(t, mbIdentity(t), "https://public.example")
	f.engineAdmit(t, tx, false)
	require.NoError(t, f.admitLegacyOutpoint(tx.TxID(), 0, "a", "https://public.example"))
	marked := make(chan struct{})
	f.store.commit = func(rev storage.TopicRevision, batch *leveldb.Batch) (bool, error) {
		ok, err := f.store.Storage.CommitIfRevision(mbTopic, rev, batch)
		if ok && bytes.Contains(batch.Dump(), []byte(mbPublicMarker)) {
			close(marked)
		}
		return ok, err
	}
	done := make(chan struct{})
	lookupIndexMu.Lock()
	go func() {
		f.maintainPublicAdmission(tx.TxID(), 0)
		close(done)
	}()
	stop := f.idx.start()
	defer stop()
	defer lookupIndexMu.Unlock()
	for _, signal := range []<-chan struct{}{done, marked} {
		select {
		case <-signal:
		case <-time.After(5 * time.Second):
			t.Fatal("public index waited for the legacy lock")
		}
	}
	f.pair(t, &transaction.Outpoint{Txid: *tx.TxID()})
	stop()
	_, err := f.read(t, "a")
	require.ErrorIs(t, err, ErrPublicAdvertIndexNotReady)
}

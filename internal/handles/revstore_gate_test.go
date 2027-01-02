package handles

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func TestRevStoreGateOwnEvictionChangedMiss(t *testing.T) {
	testRevStoreGateCompetingInsert(t, revCap, false)
}

func TestRevStoreGateLostThenEvicted(t *testing.T) {
	testRevStoreGateCompetingInsert(t, revCap, true)
}

func TestRevStoreGateBeforeCapControl(t *testing.T) {
	testRevStoreGateCompetingInsert(t, revCap-1, false)
}

// Snapshot reads bypass this wrapper. A successful live read of A during
// its insert CAS holds the owner mutex, so B cannot evict A until CAS loses.
type revCASReadDB struct {
	*revTestDB
	watchKey string
	ready    chan struct{}
}

func (d *revCASReadDB) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	raw, err := d.revTestDB.Get(key, opts)
	if err == nil && string(key) == d.watchKey {
		d.watchKey = ""
		close(d.ready)
	}
	return raw, err
}

func testRevStoreGateCompetingInsert(t *testing.T, count int, loseCAS bool) {
	t.Helper()
	f := newResolveFixture(t)
	f.mined, f.e.tip.Height = true, 175
	d := &revCASReadDB{revTestDB: revDB(t), ready: make(chan struct{})}
	s := openRevTest(t, d)
	a := f.row(2, 3, false, revPoint(1))
	b := f.row(4, 5, false, revPoint(revCap+1))
	var c string
	if loseCAS {
		c = f.row(6, 7, false, point(3))
		d.watchKey = s.prefix + "rev:" + a
	}
	proof := blockEntry(f.e, 0)
	f.answer = func(key string, fresh bool) scriptedWatchAnswer {
		switch {
		case key == c:
			return f.e.unspent()
		case key == a && !fresh:
			// Both A and B missed on snap1. Another writer inserts A first.
			for i := 1; i <= count; i++ {
				if s.update(revPoint(i).String(), proof, true, f.e.tip, f.e.reader.headers) != revWritten {
					t.Errorf("competing insert %d failed", i)
					break
				}
			}
			if !loseCAS {
				close(d.ready)
				return f.e.unspent()
			}
		case key == b && !fresh:
			select {
			case <-d.ready:
			case <-time.After(8 * time.Second):
				t.Error("B did not observe the competing write")
			}
		}
		return f.e.spent()
	}
	f.beforeReturn = func(context.Context) error {
		if f.decisions.Load() == 1 {
			require.EqualValues(t, count+1, revRead(t, d.DB, s, revCap+1).Seq)
			require.EqualValues(t, revCap-count, revRead(t, d.DB, s, 1).Seq)
		}
		return nil
	}
	f.startRevStore(d.revTestDB, s)
	f.r.cfg.Settings.CheckTimeout = 8 * time.Second
	if loseCAS {
		require.Equal(t, c, f.resolve("").Binding.RevocationOutpoint)
	} else {
		f.resolve(ReasonPeersUnconfirmed)
	}
	require.EqualValues(t, 2, f.decisions.Load())
	if count == revCap {
		require.Equal(t, []bool{false, true}, f.calls[a])
	} else {
		require.Equal(t, []bool{false}, f.calls[a])
	}
}

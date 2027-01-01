package headers

import (
	"bytes"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/syndtr/goleveldb/leveldb"
)

func mustTipRef(t *testing.T, s *Store) TipRef {
	t.Helper()
	ref, err := s.TipRef()
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func generationForks(t *testing.T, s *Store) (a, b []*wire.BlockHeader) {
	t.Helper()
	genesis, err := s.HashAtHeight(0)
	if err != nil {
		t.Fatal(err)
	}
	a, _ = buildChain(genesis, 3, saltA, 1000)
	b, _ = buildChain(genesis, 3, saltB, 2000)
	return a, b
}

func TestTipRefAdvances(t *testing.T) {
	s := tmpStore(t)
	a, b := generationForks(t, s)
	boot := mustTipRef(t, s).Gen.Boot
	check := func(height uint32, n uint64) {
		t.Helper()
		hash, err := s.HashAtHeight(height)
		if err != nil {
			t.Fatal(err)
		}
		want := TipRef{Height: height, Hash: *hash, Gen: Generation{Boot: boot, N: n}}
		if got := mustTipRef(t, s); got != want {
			t.Fatalf("TipRef = %+v, want %+v", got, want)
		}
	}
	check(0, 0)
	if err := s.AddHeaders(1, []*wire.BlockHeader{a[0], b[1]}); err == nil {
		t.Fatal("AddHeaders accepted an unlinked batch")
	}
	check(0, 0)
	if err := s.AddHeaders(1, a[:2]); err != nil {
		t.Fatal(err)
	}
	check(2, 0)
	if err := s.Rollback(2); err == nil {
		t.Fatal("Rollback accepted the current tip")
	}
	check(2, 0)
	if adopted, _, err := s.ReorgTo(b[:2]); err != nil || adopted {
		t.Fatalf("equal-work reorg: adopted = %t, err = %v", adopted, err)
	}
	check(2, 0)
	if adopted, _, err := s.ReorgTo([]*wire.BlockHeader{b[0], a[1]}); err == nil || adopted {
		t.Fatalf("unlinked reorg: adopted = %t, err = %v", adopted, err)
	}
	check(2, 0)
	if adopted, _, err := s.ReorgTo(b); err != nil || !adopted {
		t.Fatalf("heavier reorg: adopted = %t, err = %v", adopted, err)
	}
	check(3, 1)
	if err := s.Rollback(1); err != nil {
		t.Fatal(err)
	}
	check(1, 2)
}

func TestTipRefReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := NewTestStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, _ := generationForks(t, s)
	if err := s.AddHeaders(1, a); err != nil {
		t.Fatal(err)
	}
	before := mustTipRef(t, s)
	if err := s.Rollback(2); err != nil {
		t.Fatal(err)
	}
	if err := s.AddHeaders(3, a[2:]); err != nil {
		t.Fatal(err)
	}
	last := mustTipRef(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewTestStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got := mustTipRef(t, reopened)
	if got.Height != last.Height || got.Hash != last.Hash || got.Gen.N != 0 || got.Gen.Boot == last.Gen.Boot || got == before {
		t.Fatalf("reopened TipRef = %+v, previous refs = %+v, %+v", got, before, last)
	}
}

func TestTipRefRestoredChain(t *testing.T) {
	s := tmpStore(t)
	a, b := generationForks(t, s)
	if err := s.AddHeaders(1, a[:2]); err != nil {
		t.Fatal(err)
	}
	x := mustTipRef(t, s)
	if adopted, _, err := s.ReorgTo(b); err != nil || !adopted {
		t.Fatalf("reorg to Y: adopted = %t, err = %v", adopted, err)
	}
	y := mustTipRef(t, s)
	// Shorten Y so the original X has enough work to be adopted again.
	if err := s.Rollback(1); err != nil {
		t.Fatal(err)
	}
	yShort := mustTipRef(t, s)
	if adopted, _, err := s.ReorgTo(a[:2]); err != nil || !adopted {
		t.Fatalf("reorg back to X: adopted = %t, err = %v", adopted, err)
	}
	xRestored := mustTipRef(t, s)
	if err := s.Rollback(0); err != nil {
		t.Fatal(err)
	}
	genesis := mustTipRef(t, s)
	if err := s.AddHeaders(1, a[:2]); err != nil {
		t.Fatal(err)
	}
	xReadded := mustTipRef(t, s)
	for _, ref := range []TipRef{xRestored, xReadded} {
		if ref.Height != x.Height || ref.Hash != x.Hash {
			t.Fatalf("restored tip = %+v, original tip = %+v", ref, x)
		}
	}
	seen := make(map[TipRef]bool)
	for _, ref := range []TipRef{x, y, yShort, xRestored, genesis, xReadded} {
		if seen[ref] {
			t.Fatalf("repeated ref after a chain change: %+v", ref)
		}
		seen[ref] = true
	}
}

func TestTipRefReadErrors(t *testing.T) {
	s := tmpStore(t)
	if raw, ref, err := s.HeaderAtHeightRef(1); !errors.Is(err, leveldb.ErrNotFound) || raw != nil || ref != (TipRef{}) {
		t.Fatalf("missing header: raw = %x, ref = %+v, err = %v", raw, ref, err)
	}
	a, _ := generationForks(t, s)
	if err := s.AddHeaders(1, a[:1]); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Delete(heightToKey(prefixHeader, 1), nil); err != nil {
		t.Fatal(err)
	}
	if ref, err := s.TipRef(); !errors.Is(err, leveldb.ErrNotFound) || ref != (TipRef{}) {
		t.Fatalf("missing tip: ref = %+v, err = %v", ref, err)
	}
	if raw, ref, err := s.HeaderAtHeightRef(0); !errors.Is(err, leveldb.ErrNotFound) || raw != nil || ref != (TipRef{}) {
		t.Fatalf("header with missing tip: raw = %x, ref = %+v, err = %v", raw, ref, err)
	}
}

func TestTipRefConcurrent(t *testing.T) {
	s := tmpStore(t)
	a, b := generationForks(t, s)
	if err := s.AddHeaders(1, a[:1]); err != nil {
		t.Fatal(err)
	}
	boot := mustTipRef(t, s).Gen.Boot
	const changes = 120
	type snapshot struct {
		ref     TipRef
		header1 chainhash.Hash
		chain   []*wire.BlockHeader
	}
	states := make([]snapshot, changes+1)
	n, height := uint64(0), uint32(1)
	chain, other := a, b
	for i := range states {
		states[i] = snapshot{
			ref:     TipRef{Height: height, Hash: chain[height-1].BlockHash(), Gen: Generation{Boot: boot, N: n}},
			header1: chain[0].BlockHash(),
			chain:   chain,
		}
		switch height {
		case 1:
			height = 2
		case 2:
			height = 3
			chain, other = other, chain
			n++
		case 3:
			height = 1
			n++
		}
	}
	// The odd marker brackets an in-flight write. Round outwards to get the
	// range of fixture states that can have been active during a read.
	var progress atomic.Int32
	match := func(before, after int32, ref TipRef, header1 *chainhash.Hash) bool {
		for _, state := range states[before/2 : (after+1)/2+1] {
			if state.ref == ref && (header1 == nil || state.header1 == *header1) {
				return true
			}
		}
		return false
	}
	stop := make(chan struct{})
	var readers, ready sync.WaitGroup
	defer readers.Wait()
	defer close(stop)
	for range 4 {
		ready.Add(1)
		readers.Go(func() {
			ready.Done()
			for {
				before := progress.Load()
				ref, err := s.TipRef()
				after := progress.Load()
				if err != nil || !match(before, after, ref, nil) {
					t.Errorf("TipRef = %+v, err = %v, write markers [%d, %d]", ref, err, before, after)
					return
				}
				before = progress.Load()
				raw, ref, err := s.HeaderAtHeightRef(1)
				after = progress.Load()
				var header wire.BlockHeader
				if err != nil || len(raw) != 80 || header.Deserialize(bytes.NewReader(raw)) != nil {
					t.Errorf("HeaderAtHeightRef(1): raw = %x, err = %v", raw, err)
					return
				}
				hash := header.BlockHash()
				if !match(before, after, ref, &hash) {
					t.Errorf("HeaderAtHeightRef(1): hash = %s, ref = %+v, write markers [%d, %d]", hash, ref, before, after)
					return
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		})
	}
	ready.Wait()
	for i := int32(1); i <= changes; i++ {
		progress.Store(2*i - 1)
		state := states[i]
		switch state.ref.Height {
		case 2:
			if err := s.AddHeaders(2, state.chain[1:2]); err != nil {
				t.Fatal(err)
			}
		case 3:
			if adopted, _, err := s.ReorgTo(state.chain); err != nil || !adopted {
				t.Fatalf("concurrent reorg: adopted = %t, err = %v", adopted, err)
			}
		case 1:
			if err := s.Rollback(1); err != nil {
				t.Fatal(err)
			}
		}
		progress.Store(2 * i)
	}
}

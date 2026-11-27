package headers

import (
	"errors"
	"strings"
	"testing"

	"github.com/libsv/go-p2p/wire"
)

// TestForgedLowDifficultyHeaderRejected: forgedHeader976501 has valid proof
// of work at the network's easiest difficulty, on top of real block 976500.
// The proof-of-work check alone accepts it. The difficulty floor rejects it
// on every path a header takes into the store: AddHeaders, ReorgTo, P2P sync
// (forward, and the reorg path), and HTTP fallback sync (forward, and the fork
// path). All stores here are production stores (NewStore) built from real
// headers.
func TestForgedLowDifficultyHeaderRejected(t *testing.T) {
	c := loadRealChain(t)
	forged := forgedHeader(t)
	if forged.PrevBlock != c.at(976500).BlockHash() {
		t.Fatal("forged header does not build on block 976500")
	}
	if err := ValidatePoW(forged); err != nil {
		t.Fatalf("the proof-of-work check alone should accept the forged header: %v", err)
	}
	one := []*wire.BlockHeader{forged}

	t.Run("AddHeaders", func(t *testing.T) {
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
		wantFloorRejection(t, s.AddHeaders(976501, one))
		assertTipUnchanged(t, s, c, 976500)
		if err := s.AddHeaders(976501, c.span(976501, 976501)); err != nil {
			t.Fatalf("the real block 976501 after the rejection: %v", err)
		}
	})

	t.Run("ReorgTo", func(t *testing.T) {
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976510))
		adopted, _, err := s.ReorgTo(one)
		wantFloorRejection(t, err)
		if adopted {
			t.Fatal("adopted")
		}
		assertTipUnchanged(t, s, c, 976510)
	})

	t.Run("P2P sync", func(t *testing.T) {
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
		_, err := NewSyncer(s, wire.MainNet, testLogger()).SyncWith(&mockPeer{batches: [][]*wire.BlockHeader{one}})
		wantFloorRejection(t, err)
		assertTipUnchanged(t, s, c, 976500)
	})

	t.Run("P2P sync, reorg path", func(t *testing.T) {
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976510))
		_, err := NewSyncer(s, wire.MainNet, testLogger()).SyncWith(&mockPeer{batches: [][]*wire.BlockHeader{one}})
		wantFloorRejection(t, err)
		assertTipUnchanged(t, s, c, 976510)
	})

	t.Run("HTTP fallback sync", func(t *testing.T) {
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
		srv := serveSparse(t, map[uint32]*wire.BlockHeader{976500: c.at(976500), 976501: forged})
		_, err := NewSyncer(s, wire.MainNet, testLogger()).SyncFromHTTPPeer(srv.URL)
		wantFloorRejection(t, err)
		assertTipUnchanged(t, s, c, 976500)
	})

	t.Run("HTTP fallback sync, fork path", func(t *testing.T) {
		// The peer's chain leaves ours after 976500 with the forged header
		// and runs one block past our tip, so the syncer gathers its branch
		// and hands it to ReorgTo. The branch's later headers never get
		// checked: the forged one fails first.
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976505))
		peer := map[uint32]*wire.BlockHeader{976501: forged}
		for h := uint32(976495); h <= 976500; h++ {
			peer[h] = c.at(h)
		}
		for i, hdr := range withBits(forged.BlockHash(), 5, 0x1d00ffff, forged) {
			peer[976502+uint32(i)] = hdr
		}
		srv := serveSparse(t, peer)
		_, err := NewSyncer(s, wire.MainNet, testLogger()).SyncFromHTTPPeer(srv.URL)
		wantFloorRejection(t, err)
		assertTipUnchanged(t, s, c, 976505)
	})
}

// TestOutOfRangeTargetsRejected: a header on real block 976500 whose target
// is easier than the proof-of-work limit, is flagged negative or overflowing
// by SetCompact, or is zero, is rejected before its hash is compared. For
// 0x2100ffff and 0xff123456 the old check (hash at most the decoded target)
// accepted the very header rejected here.
func TestOutOfRangeTargetsRejected(t *testing.T) {
	c := loadRealChain(t)
	s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
	for _, tc := range []struct {
		bits       uint32
		why        string
		oldAccepts bool
	}{
		{0x1d010000, "easier than the proof-of-work limit", false}, // 2^224, the next value above the limit
		{0x1d01ffff, "easier than the proof-of-work limit", false},
		{0x2100ffff, "easier than the proof-of-work limit", true},
		{0xff123456, "overflow", true},
		{0x1d80ffff, "negative", false},
		{0x00000000, "zero", false},
		{0x01003456, "zero", false},
	} {
		hdr := *c.at(976501)
		hdr.Bits = tc.bits
		err := s.AddHeaders(976501, []*wire.BlockHeader{&hdr})
		if !errors.Is(err, ErrTargetOutOfRange) || !strings.Contains(err.Error(), tc.why) {
			t.Fatalf("bits 0x%08x: err = %v, want ErrTargetOutOfRange (%s)", tc.bits, err, tc.why)
		}
		if tc.oldAccepts {
			hash := hdr.BlockHash()
			old := compactToBig(hdr.Bits)
			if old.Sign() <= 0 || hashToBig(hash[:]).Cmp(old) > 0 {
				t.Fatalf("bits 0x%08x: the old check would not have accepted this header", tc.bits)
			}
		}
	}
	assertTipUnchanged(t, s, c, 976500)
}

// TestForkBelowCheckpointRejected: a chain that branches below the
// checkpoint cannot replace the checkpoint block, whether it reaches the
// checkpoint height (with another block there) or ends below it with more
// work. A store whose chain does not hold the checkpoint block can still
// reorg to the chain that does, and reorgs above the checkpoint work as
// before. Fork branches without real proof of work use a store that skips
// only the hash comparison; the self-heal cases use production stores.
func TestForkBelowCheckpointRejected(t *testing.T) {
	c := loadRealChain(t)
	cp := uint32(mainnetCheckpointHeight)

	t.Run("a fork through the checkpoint height without the checkpoint block", func(t *testing.T) {
		s := openSeededStore(t, hashSkipStore, c.first, c.span(c.first, 976050))
		fork := relinked(c.at(975950).BlockHash(), c.span(975951, 976060), 0x01)
		adopted, _, err := s.ReorgTo(fork)
		if !errors.Is(err, ErrCheckpointMismatch) || adopted {
			t.Fatalf("adopted=%v err=%v, want ErrCheckpointMismatch", adopted, err)
		}
		assertTipUnchanged(t, s, c, 976050)
	})

	t.Run("a heavier fork that ends below the checkpoint", func(t *testing.T) {
		s := openSeededStore(t, hashSkipStore, c.first, c.span(c.first, 976050))
		fork := withBits(c.at(975950).BlockHash(), 40, 0x03000001, c.at(975951))
		if CumulativeWork(fork).Cmp(CumulativeWork(c.span(975951, 976050))) <= 0 {
			t.Fatal("the fork should carry more work than the blocks it would replace")
		}
		adopted, _, err := s.ReorgTo(fork)
		if !errors.Is(err, ErrCheckpointMismatch) || adopted {
			t.Fatalf("adopted=%v err=%v, want ErrCheckpointMismatch", adopted, err)
		}
		assertTipUnchanged(t, s, c, 976050)
	})

	t.Run("the same kind of fork on a store not yet at the checkpoint", func(t *testing.T) {
		s := openSeededStore(t, hashSkipStore, c.first, c.span(c.first, 975990))
		fork := withBits(c.at(975900).BlockHash(), 40, 0x03000001, c.at(975901))
		adopted, forkHeight, err := s.ReorgTo(fork)
		if err != nil || !adopted || forkHeight != 975900 || s.Tip() != 975940 {
			t.Fatalf("adopted=%v fork=%d tip=%d err=%v, want adopted at 975900 to tip 975940", adopted, forkHeight, s.Tip(), err)
		}
	})

	t.Run("a store holding another block at the checkpoint height reorgs to the checkpoint", func(t *testing.T) {
		stale := relinked(c.at(cp-1).BlockHash(), c.span(cp, cp+10), 0x01)
		s := openSeededStore(t, productionStore, c.first, append(append([]*wire.BlockHeader{}, c.span(c.first, cp-1)...), stale...))
		adopted, forkHeight, err := s.ReorgTo(c.span(cp, cp+20))
		if err != nil || !adopted || forkHeight != cp-1 {
			t.Fatalf("adopted=%v fork=%d err=%v, want adopted at %d", adopted, forkHeight, err, cp-1)
		}
		assertRealHash(t, s, c, cp, cp+20)
	})

	t.Run("a store on a stale tip above the checkpoint reorgs as before", func(t *testing.T) {
		stale := relinked(c.at(976100).BlockHash(), c.span(976101, 976105), 0x01)
		s := openSeededStore(t, productionStore, c.first, append(append([]*wire.BlockHeader{}, c.span(c.first, 976100)...), stale...))
		adopted, forkHeight, err := s.ReorgTo(c.span(976101, 976110))
		if err != nil || !adopted || forkHeight != 976100 {
			t.Fatalf("adopted=%v fork=%d err=%v, want adopted at 976100", adopted, forkHeight, err)
		}
		assertRealHash(t, s, c, 976101, 976110)
		if st := s.DifficultyCheck(); st.Checked != 10 || st.Mismatches != 0 {
			t.Fatalf("difficulty check %+v, want 10 checked and no mismatch", st)
		}
	})
}

func wantFloorRejection(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrDifficultyFloor) {
		t.Fatalf("err = %v, want ErrDifficultyFloor", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "prev hash mismatch") {
		t.Fatalf("a rule rejection must not read as a prev-hash mismatch (anvil doctor rebuilds the store on that): %v", err)
	}
}

// assertTipUnchanged fails unless the store's tip is still the real block at
// height tip.
func assertTipUnchanged(t *testing.T, s *Store, c *realChain, tip uint32) {
	t.Helper()
	if s.Tip() != tip {
		t.Fatalf("tip %d, want %d", s.Tip(), tip)
	}
	assertRealHash(t, s, c, tip)
	if tip >= mainnetCheckpointHeight {
		assertRealHash(t, s, c, mainnetCheckpointHeight)
	}
}

package headers

import (
	"errors"
	"math/big"
	"testing"
)

// TestRealHeadersPassEveryRule runs the header rules, with the production
// values (mainnetRules), over all 3,200 real mainnet headers of the fixture,
// calling the rule functions directly: each header passes the proof-of-work
// check (target range, then hash), links to the one before it, the checkpoint
// height holds the checkpoint block, every header with 144 before it in the
// fixture passes the difficulty floor (the store applies the floor only above
// the checkpoint; this applies it across the fixture), and the exact
// difficulty algorithm gives the bits of every header with 147 before it.
func TestRealHeadersPassEveryRule(t *testing.T) {
	c := loadRealChain(t)
	r := mainnetRules()
	win := newRuleWindow(c.first, len(c.hdrs))
	var floorChecked, daaChecked, offMiddle int
	minRatio, maxRatio := 1e9, 0.0
	var minAt uint32
	sawCheckpoint := false
	for i, hdr := range c.hdrs {
		h := c.first + uint32(i)
		if err := ValidatePoW(hdr); err != nil {
			t.Fatalf("height %d: %v", h, err)
		}
		if i > 0 && hdr.PrevBlock != c.hdrs[i-1].BlockHash() {
			t.Fatalf("height %d does not link to %d", h, h-1)
		}
		if h == r.checkpoint.height {
			if got := hdr.BlockHash(); got != r.checkpoint.hash {
				t.Fatalf("fixture block %d is %s, the checkpoint is %s", h, got, r.checkpoint.hash)
			}
			sawCheckpoint = true
		}
		work := WorkForHeader(hdr)
		if win.has(h-floorWindow, h-1) {
			if err := win.checkFloor(h, work); err != nil {
				t.Fatalf("height %d: %v", h, err)
			}
			floorChecked++
			sum := win.workSum(h-floorWindow, h-1)
			ratio, _ := new(big.Float).Quo(
				new(big.Float).SetInt(new(big.Int).Mul(work, big.NewInt(floorWindow))),
				new(big.Float).SetInt(sum)).Float64()
			if ratio < minRatio {
				minRatio, minAt = ratio, h
			}
			if ratio > maxRatio {
				maxRatio = ratio
			}
		}
		if want, ok := win.expectedBits(h, r); ok {
			daaChecked++
			if want != hdr.Bits {
				t.Errorf("height %d: bits 0x%08x, the difficulty algorithm gives 0x%08x", h, hdr.Bits, want)
			}
			if win.suitable(h-1) != h-2 || win.suitable(h-1-daaWindow) != h-2-daaWindow {
				offMiddle++
			}
		}
		win.push(hdr.Timestamp.Unix(), work)
	}
	if !sawCheckpoint {
		t.Fatal("the fixture does not hold the checkpoint height")
	}
	if floorChecked != fixtureCount-floorWindow {
		t.Fatalf("floor checked %d headers, want %d", floorChecked, fixtureCount-floorWindow)
	}
	if daaChecked != fixtureCount-priorHeaders {
		t.Fatalf("difficulty algorithm checked %d headers, want %d", daaChecked, fixtureCount-priorHeaders)
	}
	// Real timestamps are not always in order, so the median-of-three choice
	// at the window's ends picks a block other than the middle one; the
	// fixture must exercise that path for the zero-mismatch result to cover it.
	if offMiddle == 0 {
		t.Fatal("no difficulty computation in the fixture picked a block other than the middle one")
	}
	// The floor's margin (rules.go): the difficulty algorithm cannot set a
	// header's work below about 142/288 of the average before it.
	if minRatio < 0.49 {
		t.Fatalf("height %d has %.4f times the average work before it, below the algorithm's half-bound", minAt, minRatio)
	}
	t.Logf("floor: %d headers, work/average from %.4f (height %d) to %.4f; difficulty algorithm: %d headers, 0 mismatches, %d with a non-middle median",
		floorChecked, minRatio, minAt, maxRatio, daaChecked, offMiddle)
}

// TestRealStorePastCheckpointKeepsSyncing: a production store already synced
// past the checkpoint, to 976500, from real headers, keeps taking the real
// chain after it in batches of 1, 50 and the remaining 698 headers, and the
// observe-only difficulty check sees each of them and finds no difference.
func TestRealStorePastCheckpointKeepsSyncing(t *testing.T) {
	c := loadRealChain(t)
	s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
	next := uint32(976501)
	for _, n := range []uint32{1, 50, c.last() - 976551} {
		if err := s.AddHeaders(next, c.span(next, next+n-1)); err != nil {
			t.Fatalf("batch of %d at %d: %v", n, next, err)
		}
		next += n
	}
	if s.Tip() != c.last() {
		t.Fatalf("tip %d, want %d", s.Tip(), c.last())
	}
	assertRealHash(t, s, c, mainnetCheckpointHeight, 976501, c.last())
	st := s.DifficultyCheck()
	if st.Mode != "observe" || st.Checked != uint64(c.last()-976500) || st.Mismatches != 0 || st.LastMismatch != nil {
		t.Fatalf("difficulty check %+v, want %d checked and no mismatch", st, c.last()-976500)
	}
}

// TestRealFirstSyncAcrossCheckpoint: a production store reaching the
// checkpoint height for the first time takes the real chain through it, both
// when a batch starts at the checkpoint and when the store holds only one
// header below the batches (a store with a gap: the rules read what is there).
func TestRealFirstSyncAcrossCheckpoint(t *testing.T) {
	c := loadRealChain(t)
	cp := uint32(mainnetCheckpointHeight)

	t.Run("a batch starting at the checkpoint", func(t *testing.T) {
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, cp-1))
		if err := s.AddHeaders(cp, c.span(cp, c.last())); err != nil {
			t.Fatal(err)
		}
		assertRealHash(t, s, c, cp, c.last())
		if st := s.DifficultyCheck(); st.Checked != uint64(c.last()-cp) || st.Mismatches != 0 {
			t.Fatalf("difficulty check %+v, want %d checked and no mismatch", st, c.last()-cp)
		}
	})

	t.Run("P2P-sized batches over a store holding one header", func(t *testing.T) {
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, c.first))
		for from := c.first + 1; from <= c.last(); from += maxHeadersPerMsg {
			to := min(from+maxHeadersPerMsg-1, c.last())
			if err := s.AddHeaders(from, c.span(from, to)); err != nil {
				t.Fatalf("batch %d-%d: %v", from, to, err)
			}
		}
		assertRealHash(t, s, c, cp, c.last())
		if st := s.DifficultyCheck(); st.Checked != uint64(c.last()-cp) || st.Mismatches != 0 {
			t.Fatalf("difficulty check %+v, want %d checked and no mismatch", st, c.last()-cp)
		}
	})
}

// TestRealCheckpointEnforcedOnlyAtItsHeight: the checkpoint rule takes only
// the checkpoint block at the checkpoint height, and puts no limit on the
// block at any other height. The store skips the hash comparison
// (NewTestStore) so a changed header can stand in for a competing block; the
// other rules still apply.
func TestRealCheckpointEnforcedOnlyAtItsHeight(t *testing.T) {
	c := loadRealChain(t)
	cp := uint32(mainnetCheckpointHeight)

	t.Run("another block at the checkpoint height", func(t *testing.T) {
		s := openSeededStore(t, hashSkipStore, c.first, c.span(c.first, cp-1))
		other := relinked(c.at(cp-1).BlockHash(), c.span(cp, cp), 0x01)
		if err := s.AddHeaders(cp, other); !errors.Is(err, ErrCheckpointMismatch) {
			t.Fatalf("err = %v, want ErrCheckpointMismatch", err)
		}
		if s.Tip() != cp-1 {
			t.Fatalf("tip moved to %d", s.Tip())
		}
		if err := s.AddHeaders(cp, c.span(cp, cp)); err != nil {
			t.Fatalf("the checkpoint block itself: %v", err)
		}
	})

	t.Run("another block just below the checkpoint height", func(t *testing.T) {
		s := openSeededStore(t, hashSkipStore, c.first, c.span(c.first, cp-2))
		if err := s.AddHeaders(cp-1, relinked(c.at(cp-2).BlockHash(), c.span(cp-1, cp-1), 0x01)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("another block just above the checkpoint height", func(t *testing.T) {
		s := openSeededStore(t, hashSkipStore, c.first, c.span(c.first, cp))
		if err := s.AddHeaders(cp+1, relinked(c.at(cp).BlockHash(), c.span(cp+1, cp+1), 0x01)); err != nil {
			t.Fatal(err)
		}
	})
}

// assertRealHash fails unless s holds the fixture's block at each height.
func assertRealHash(t *testing.T, s *Store, c *realChain, heights ...uint32) {
	t.Helper()
	for _, h := range heights {
		got, err := s.HashAtHeight(h)
		if err != nil {
			t.Fatalf("hash at %d: %v", h, err)
		}
		if want := c.at(h).BlockHash(); *got != want {
			t.Fatalf("block at %d is %s, want %s", h, got, want)
		}
	}
}

package headers

import "testing"

// TestHoldsBlockAtDepthChecksTheExactBlock: the block at a height must be
// the named block, at least the minimum depth deep; the same height on a
// replacing branch, or a shallower tip, does not hold.
func TestHoldsBlockAtDepthChecksTheExactBlock(t *testing.T) {
	s := tmpStore(t)
	genesis, _ := s.HashAtHeight(0)
	main, _ := buildChain(genesis, 6, saltA, 1000)
	if err := s.AddHeaders(1, main); err != nil {
		t.Fatal(err)
	}
	pinned := main[0].BlockHash() // height 1, six deep at tip 6
	if !s.HoldsBlockAtDepth(&pinned, 1, 6) {
		t.Fatal("the active block at the minimum depth must hold")
	}
	if s.HoldsBlockAtDepth(&pinned, 1, 7) {
		t.Fatal("a block shallower than the minimum must not hold")
	}
	if s.HoldsBlockAtDepth(&pinned, 2, 1) || s.HoldsBlockAtDepth(&pinned, 7, 1) || s.HoldsBlockAtDepth(nil, 1, 1) {
		t.Fatal("another height, a height above the tip, or no hash must not hold")
	}
	fork, _ := buildChain(genesis, 8, saltB, 5000)
	if adopted, _, err := s.ReorgTo(fork); err != nil || !adopted {
		t.Fatalf("reorg: adopted %v (%v)", adopted, err)
	}
	if s.HoldsBlockAtDepth(&pinned, 1, 1) {
		t.Fatal("a block replaced at its height must not hold, however deep the height is")
	}
	replaced := fork[0].BlockHash()
	if !s.HoldsBlockAtDepth(&replaced, 1, 8) {
		t.Fatal("the replacing block must hold")
	}
}

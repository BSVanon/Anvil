package headers

import (
	"math/big"
	"math/rand"
	"testing"

	"github.com/libsv/go-p2p/wire"
)

func workOf(bits uint32) *big.Int { return WorkForHeader(&wire.BlockHeader{Bits: bits}) }

func targetOf(bits uint32) *big.Int {
	v, _, _ := decodeCompact(bits)
	return v
}

// nodeChain builds a chain the way the BSV node's difficulty tests do
// (GetBlockIndex in src/test/pow_tests.cpp): from a genesis block, each block
// a time interval after the one before it, with the given bits.
type nodeChain struct {
	w    *ruleWindow
	r    *chainRules
	tip  uint32
	time int64
}

func newNodeChain(genesisTime int64, bits uint32, r *chainRules) *nodeChain {
	c := &nodeChain{w: newRuleWindow(0, 2600), r: r, time: genesisTime}
	c.w.push(genesisTime, workOf(bits))
	return c
}

func (c *nodeChain) add(interval int64, bits uint32) {
	c.time += interval
	c.w.push(c.time, workOf(bits))
	c.tip++
}

// next is GetNextCashWorkRequired at the tip: the bits the next block needs.
func (c *nodeChain) next(t *testing.T) uint32 {
	t.Helper()
	bits, ok := c.w.expectedBits(c.tip+1, c.r)
	if !ok {
		t.Fatalf("no difficulty result above height %d", c.tip)
	}
	return bits
}

// TestDifficultyAlgorithmMatchesNodeTest replays cash_difficulty_test from
// the BSV node's src/test/pow_tests.cpp, at the commit daa.go cites, step by
// step with its mainnet parameters, and checks every value it checks: steady
// difficulty, a skewed timestamp skipped by the median of three, slow and
// fast rises, falls, the bounded window, and the proof-of-work limit. The
// node's test calls GetNextCashWorkRequired directly, without the daaHeight
// switch, so daaHeight is 0 here.
func TestDifficultyAlgorithmMatchesNodeTest(t *testing.T) {
	r := &chainRules{powLimit: mainnetPowLimit, daaHeight: 0}
	powLimitBits := getCompact(mainnetPowLimit)
	initialBits := getCompact(new(big.Int).Rsh(mainnetPowLimit, 4))
	if powLimitBits != 0x1d00ffff || initialBits != 0x1c0fffff {
		t.Fatalf("limit bits 0x%08x, initial bits 0x%08x", powLimitBits, initialBits)
	}
	c := newNodeChain(1269211443, initialBits, r)
	for i := 1; i < 2050; i++ {
		c.add(600, initialBits)
	}
	nBits := c.next(t)
	same := func(step string) {
		t.Helper()
		if got := c.next(t); got != nBits {
			t.Fatalf("%s, height %d: 0x%08x, want unchanged 0x%08x", step, c.tip+1, got, nBits)
		}
	}
	want := func(step string, bits uint32) {
		t.Helper()
		if nBits != bits {
			t.Fatalf("%s: 0x%08x, the node's test expects 0x%08x", step, nBits, bits)
		}
	}
	// step adds a block and moves nBits to the next value, which must move
	// in the given direction by less than the current target >> shift.
	step := func(interval int64, harder bool, shift uint) {
		t.Helper()
		c.add(interval, nBits)
		next := c.next(t)
		cur, nt := targetOf(nBits), targetOf(next)
		diff := new(big.Int).Sub(cur, nt)
		if !harder {
			diff.Neg(diff)
		}
		if diff.Sign() <= 0 || diff.Cmp(new(big.Int).Rsh(cur, shift)) >= 0 || nt.Cmp(mainnetPowLimit) > 0 {
			t.Fatalf("height %d: 0x%08x -> 0x%08x", c.tip+1, nBits, next)
		}
		nBits = next
	}

	for j := 0; j < 10; j++ {
		c.add(600, nBits)
		same("a block every 10 minutes")
	}
	c.add(6000, nBits)
	same("a block far in the future")
	c.add(2*600-6000, nBits)
	same("then a block at the expected time")
	for j := 0; j < 20; j++ {
		c.add(600, nBits)
		same("after the skewed block")
	}
	c.add(550, nBits)
	same("the first slightly faster block")
	for j := 0; j < 10; j++ {
		step(550, true, 10)
	}
	want("slightly faster blocks", 0x1c0fe7b1)
	for j := 0; j < 20; j++ {
		step(10, true, 4)
	}
	want("much faster blocks", 0x1c0db19f)
	c.add(6000, nBits)
	nBits = c.next(t)
	want("the first much slower block", 0x1c0d9222)
	for j := 0; j < 93; j++ {
		step(6000, false, 3)
	}
	want("much slower blocks", 0x1c2f13b9)
	c.add(6000, nBits)
	nBits = c.next(t)
	want("the bounded window", 0x1c2ee9bf)
	for j := 0; j < 192; j++ {
		step(6000, false, 3)
	}
	want("down to the limit", 0x1d00ffff)
	for j := 0; j < 5; j++ {
		c.add(6000, nBits)
		same("at the limit")
	}
}

// TestSuitableIsTheNodeMedian: GetSuitableBlock's sorting network, for every
// order of three times and for ties, picks the same block as the node.
func TestSuitableIsTheNodeMedian(t *testing.T) {
	for _, tc := range []struct {
		t0, t1, t2 int64  // times at h-2, h-1, h
		want       uint32 // 0 for h-2, 1 for h-1, 2 for h
	}{
		{1, 2, 3, 1}, {3, 2, 1, 1}, {3, 1, 2, 2}, {2, 3, 1, 0}, {1, 3, 2, 2}, {2, 1, 3, 0},
		{5, 5, 5, 1}, {5, 7, 5, 2}, {7, 5, 5, 1}, {5, 5, 7, 1}, {5, 3, 5, 0},
	} {
		w := newRuleWindow(100, 3)
		for _, tm := range []int64{tc.t0, tc.t1, tc.t2} {
			w.push(tm, big.NewInt(1))
		}
		if got := w.suitable(102); got != 100+tc.want {
			t.Errorf("times %d, %d, %d: picked height %d, want %d", tc.t0, tc.t1, tc.t2, got, 100+tc.want)
		}
	}
}

// steadyWindow holds n headers from height base, each with the given bits
// and spacing seconds after the one before it.
func steadyWindow(base uint32, n int, bits uint32, spacing int64) *ruleWindow {
	w := newRuleWindow(base, n)
	for i := 0; i < n; i++ {
		w.push(1600000000+int64(i)*spacing, workOf(bits))
	}
	return w
}

// TestExpectedBitsVectors: constant-spacing windows whose result follows
// from the formula by hand: steady spacing keeps the bits; spacing at or
// past half or double 600 seconds hits the timespan clamp (72 or 288
// spacings), so the work doubles or halves; and a result easier than the
// limit is the limit.
func TestExpectedBitsVectors(t *testing.T) {
	regtest, mainnet := testRules(checkpoint{}), mainnetRules()
	for _, tc := range []struct {
		name    string
		base    uint32
		r       *chainRules
		bits    uint32
		spacing int64
		want    uint32
	}{
		{"steady", 0, regtest, 0x2000ffff, 600, 0x2000ffff},
		{"fast, at the 72-spacing clamp", 0, regtest, 0x2000ffff, 300, 0x1f7fffff},
		{"faster, clamped", 0, regtest, 0x2000ffff, 1, 0x1f7fffff},
		{"slow, at the 288-spacing clamp", 0, regtest, 0x2000ffff, 1200, 0x2001ffff},
		{"slower, clamped", 0, regtest, 0x2000ffff, 100000, 0x2001ffff},
		{"easier than the limit", 0, regtest, 0x207fffff, 1200, 0x207fffff},
		{"mainnet steady at the limit", 600000, mainnet, 0x1d00ffff, 600, 0x1d00ffff},
		{"mainnet slow at the limit", 600000, mainnet, 0x1d00ffff, 1200, 0x1d00ffff},
		{"mainnet steady", 600000, mainnet, 0x18207256, 600, 0x18207256},
	} {
		got, ok := steadyWindow(tc.base, priorHeaders, tc.bits, tc.spacing).expectedBits(tc.base+priorHeaders, tc.r)
		if !ok || got != tc.want {
			t.Errorf("%s: 0x%08x (ok %v), want 0x%08x", tc.name, got, ok, tc.want)
		}
	}
}

// TestExpectedBitsWhereItApplies: on mainnet the algorithm applies to a
// header whose parent is at or above daaHeight, and only with all 147
// headers before it in the window.
func TestExpectedBitsWhereItApplies(t *testing.T) {
	mainnet, regtest := mainnetRules(), testRules(checkpoint{})
	if _, ok := steadyWindow(mainnetDAAHeight-priorHeaders+1, priorHeaders, 0x1d00ffff, 600).expectedBits(mainnetDAAHeight+1, mainnet); !ok {
		t.Error("not applied to the header whose parent is at daaHeight")
	}
	if _, ok := steadyWindow(mainnetDAAHeight-priorHeaders, priorHeaders, 0x1d00ffff, 600).expectedBits(mainnetDAAHeight, mainnet); ok {
		t.Error("applied to the header whose parent is just below daaHeight")
	}
	if _, ok := steadyWindow(1001, priorHeaders-1, 0x2000ffff, 600).expectedBits(1000+priorHeaders, regtest); ok {
		t.Error("applied with 146 headers in the window")
	}
	if _, ok := steadyWindow(0, priorHeaders, 0x2000ffff, 600).expectedBits(priorHeaders-1, regtest); ok {
		t.Error("applied below height 147")
	}
	if _, ok := steadyWindow(0, priorHeaders, 0, 600).expectedBits(priorHeaders, regtest); ok {
		t.Error("applied to a window with no work (the node would divide by zero)")
	}
}

// TestRulesOnRandomWindows: on windows of random times (in order, out of
// order, equal and far apart) and random bits (flagged, zero and
// out-of-range ones included), the floor and the difficulty algorithm never
// panic, and a difficulty result is always a target the range check accepts.
func TestRulesOnRandomWindows(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	randomBits := func() uint32 {
		switch rng.Intn(3) {
		case 0:
			return rng.Uint32()
		case 1:
			return uint32(0x17+rng.Intn(8))<<24 | uint32(rng.Intn(0x1000000))
		default:
			return uint32(rng.Intn(0x22))<<24 | uint32(rng.Intn(0x1000000))
		}
	}
	all := []*chainRules{mainnetRules(), testRules(checkpoint{})}
	for i := 0; i < 400; i++ {
		r := all[i%2]
		base := uint32(rng.Intn(1000))
		if i%2 == 0 {
			base += mainnetDAAHeight
		}
		n := 1 + rng.Intn(2*priorHeaders)
		w := newRuleWindow(base, n)
		tm := int64(rng.Uint32())
		for j := 0; j < n; j++ {
			switch rng.Intn(4) {
			case 0:
				tm += int64(rng.Intn(1200))
			case 1:
				tm -= int64(rng.Intn(3000))
			case 2: // the same time again
			default:
				tm = int64(rng.Uint32())
			}
			w.push(tm, workOf(randomBits()))
		}
		for k := 0; k < 8; k++ {
			h := base + uint32(rng.Intn(n+2))
			_ = w.checkFloor(h, workOf(randomBits()))
			if bits, ok := w.expectedBits(h, r); ok {
				if _, err := checkTarget(bits, r.powLimit); err != nil {
					t.Fatalf("window %d, height %d: result 0x%08x: %v", i, h, bits, err)
				}
			}
		}
	}
}

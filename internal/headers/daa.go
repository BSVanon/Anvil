package headers

import "math/big"

// The exact difficulty algorithm, for the observe-only check (observe.go).
// It is a port of GetNextCashWorkRequired and the helpers it calls in the
// BSV node, at
// https://github.com/bitcoin-sv/bitcoin-sv/blob/6504a3aff65ba97c0f6c80962b033e35ecbfed4b/src/pow.cpp
// with SetCompact and GetCompact from src/arith_uint256.cpp and
// GetBlockProof from src/block_index.cpp in the same tree. On mainnet,
// GetNextWorkRequired uses it for every header whose parent is at or above
// consensus.daaHeight (504031), so for every header above the checkpoint.
// The testnet-only minimum-difficulty branch does not apply to mainnet and
// is not ported.
//
// Chain work: the node's chain work of a block is the sum of GetBlockProof
// over it and its ancestors, and GetBlockProof(bits) = 2^256 / (target + 1)
// rounded down, or 0 for bits SetCompact flags or that decode to zero.
// WorkForHeader returns exactly that for every bits value, so the difference
// in chain work between two blocks is the sum of WorkForHeader over the
// headers after the first, up to and including the last.

const (
	daaWindow          = 144 // blocks between the first and last suitable blocks' anchors
	targetSpacing      = 600 // consensus.nPowTargetSpacing, seconds
	minTimespanSpacing = 72  // ComputeTarget clamps the timespan to 72..288 spacings
	maxTimespanSpacing = 288
)

var (
	two256  = new(big.Int).Lsh(big.NewInt(1), 256)
	mask256 = new(big.Int).Sub(two256, big.NewInt(1)) // arith_uint256 arithmetic is mod 2^256
)

// expectedBits returns the compact target GetNextCashWorkRequired requires
// of the header at height h, from the 147 headers before it in the window.
// It returns false when the window lacks any of them, when the algorithm does
// not apply at h, or where the node itself would fail (a zero divisor).
func (w *ruleWindow) expectedBits(h uint32, r *chainRules) (uint32, bool) {
	if h < priorHeaders || h-1 < r.daaHeight || !w.has(h-priorHeaders, h-1) {
		return 0, false
	}
	// pindexPrev is at h-1. The last suitable block is the median of h-3..h-1;
	// the first is the median of the three ending at the ancestor 144 blocks
	// below pindexPrev, h-147..h-145.
	last := w.suitable(h - 1)
	first := w.suitable(h - 1 - daaWindow)

	// ComputeTarget(first, last).
	work := w.workSum(first+1, last) // GetChainWork(last) - GetChainWork(first)
	work.And(work, mask256)
	work.Mul(work, big.NewInt(targetSpacing))
	work.And(work, mask256)
	span := w.time(last) - w.time(first)
	if span > maxTimespanSpacing*targetSpacing {
		span = maxTimespanSpacing * targetSpacing
	} else if span < minTimespanSpacing*targetSpacing {
		span = minTimespanSpacing * targetSpacing
	}
	work.Quo(work, big.NewInt(span))
	if work.Sign() == 0 {
		return 0, false
	}
	// (-work) / work: -work is 2^256 - work in 256-bit arithmetic.
	next := new(big.Int).Sub(two256, work)
	next.Quo(next, work)

	if next.Cmp(r.powLimit) > 0 {
		return getCompact(r.powLimit), true
	}
	return getCompact(next), true
}

// suitable ports GetSuitableBlock: of the headers at h-2, h-1 and h, the one
// with the median time, found by the same three-step sorting network with
// the same strict comparisons, so equal times resolve exactly as the node
// resolves them.
func (w *ruleWindow) suitable(h uint32) uint32 {
	b := [3]uint32{h - 2, h - 1, h}
	if w.time(b[0]) > w.time(b[2]) {
		b[0], b[2] = b[2], b[0]
	}
	if w.time(b[0]) > w.time(b[1]) {
		b[0], b[1] = b[1], b[0]
	}
	if w.time(b[1]) > w.time(b[2]) {
		b[1], b[2] = b[2], b[1]
	}
	return b[1]
}

// getCompact ports arith_uint256::GetCompact for a value from 0 to 2^256 - 1,
// with fNegative false.
func getCompact(v *big.Int) uint32 {
	size := uint32((v.BitLen() + 7) / 8)
	var compact uint32
	if size <= 3 {
		compact = uint32(v.Uint64() << (8 * (3 - size))) //nolint:gosec // v < 2^24 here, so the shifted value fits
	} else {
		compact = uint32(new(big.Int).Rsh(v, uint(8*(size-3))).Uint64()) //nolint:gosec // the shifted value is below 2^24
	}
	// The 0x00800000 bit is the sign; if it is set, move one byte into the
	// exponent.
	if compact&0x00800000 != 0 {
		compact >>= 8
		size++
	}
	return compact | size<<24
}

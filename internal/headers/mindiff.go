package headers

// The testnet minimum-difficulty rule. On a network whose
// consensus.fPowAllowMinDifficultyBlocks is set (testnet; chainnet's
// MinDifficultyBlocks), GetNextCashWorkRequired in the BSV node's
// src/pow.cpp returns the proof-of-work limit for a block whose time is more
// than twice the target spacing (2 x 600 seconds) after its parent's:
//
//	if (params.fPowAllowMinDifficultyBlocks &&
//	    (pblock->GetBlockTime() > pindexPrev->GetBlockTime() + 2 * params.nPowTargetSpacing))
//	    return UintToArith256(params.powLimit).GetCompact();
//
// Teranode's port, services/blockchain/Difficulty.go (v0.16.1,
// CalcNextWorkRequiredFrom), applies the same test before the 144-block
// window. The rule is checked here before that window too, and only where
// the cw-144 algorithm applies (parent at or above the DAA height). Such a
// block is also exempt from the difficulty floor: the algorithm itself
// allows it the least possible work, so the floor's bound on what the
// algorithm can produce does not hold for it. The exemption is bounded by
// the node's clock (minDifficultyFutureBound, floorExempt).

// minDifficultyFutureBound is how far past the node's clock, in seconds, a
// header's time may be for the header to keep the minimum-difficulty
// exemption from the floor: two hours, the bound a BSV node puts on every
// block's time (Teranode v0.16.1 model/Block.go, checkHeaderContextual step
// 2, refuses a block whose time is more than two hours in the future).
// Without it each forged minimum-difficulty header may claim a time 1201
// seconds after its parent's with no end, so a long chain of them costs a
// forger almost nothing; with it the forger runs at most about six such
// headers ahead of the clock before the floor applies again. Mainnet has no
// minimum-difficulty rule, so the bound never applies there.
const minDifficultyFutureBound = 2 * 60 * 60

// floorExempt reports whether the header at height h, with time t, is exempt
// from the difficulty floor: it falls under the minimum-difficulty rule and t
// is at most now + minDifficultyFutureBound.
func (w *ruleWindow) floorExempt(h uint32, t, now int64, r *chainRules) bool {
	return w.minDifficultyBlock(h, t, r) && t <= now+minDifficultyFutureBound
}

// minDifficultyBlock reports whether the header at height h, with time t,
// falls under the minimum-difficulty rule: the network allows such blocks
// and t is more than 2 x targetSpacing after the time of the header at h-1.
// It is false when the window lacks the header at h-1.
func (w *ruleWindow) minDifficultyBlock(h uint32, t int64, r *chainRules) bool {
	if !r.minDifficulty || h == 0 || !w.has(h-1, h-1) {
		return false
	}
	return t > w.time(h-1)+2*targetSpacing
}

// expectedBitsAt is expectedBits for a header with time t: under the
// minimum-difficulty rule, and where the difficulty algorithm applies, the
// required bits are the compact proof-of-work limit.
func (w *ruleWindow) expectedBitsAt(h uint32, t int64, r *chainRules) (uint32, bool) {
	if h >= 1 && h-1 >= r.daaHeight && w.minDifficultyBlock(h, t, r) {
		return getCompact(r.powLimit), true
	}
	return w.expectedBits(h, r)
}

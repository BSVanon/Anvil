package headers

import (
	"math/big"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
)

// TestMinimumDifficultyBoundary: the rule is strict, as pow.cpp's
// GetBlockTime() > pindexPrev->GetBlockTime() + 2 * nPowTargetSpacing is. A
// header exactly 1200 seconds after its parent is not under the rule; one at
// 1201 seconds is. A mainnet rule set never applies it.
func TestMinimumDifficultyBoundary(t *testing.T) {
	const parentHeight, parentTime = 1700000, 1700000000
	rules := rulesFor(chainnet.Testnet)
	window := newRuleWindow(parentHeight, 1)
	window.push(parentTime, big.NewInt(1000))
	h := uint32(parentHeight + 1)

	for _, tc := range []struct {
		delta int64
		want  bool
	}{{0, false}, {1199, false}, {1200, false}, {1201, true}, {3600, true}} {
		if got := window.minDifficultyBlock(h, parentTime+tc.delta, rules); got != tc.want {
			t.Errorf("a header %d seconds after its parent: under the rule %v, want %v", tc.delta, got, tc.want)
		}
	}
	if bits, ok := window.expectedBitsAt(h, parentTime+1201, rules); !ok || bits != getCompact(rules.powLimit) {
		t.Errorf("1201 seconds: required bits 0x%08x (%v), want the proof-of-work limit", bits, ok)
	}
	if _, ok := window.expectedBitsAt(h, parentTime+1200, rules); ok {
		t.Error("1200 seconds: the minimum-difficulty bits were required")
	}
	if window.minDifficultyBlock(h, parentTime+1201, mainnetRules()) {
		t.Error("the rule applied under mainnet's rules")
	}
}

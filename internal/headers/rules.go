package headers

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// Header rules applied to every header before it is stored, on top of the
// prev-hash linkage and most-work checks in AddHeaders and ReorgTo. Both the
// BSV P2P sync and the HTTP fallback sync store headers only through those
// two functions, so both paths are held to every rule.
//
//   - Proof of work (CheckProofOfWork in the BSV node's src/pow.cpp): the
//     compact target must decode, as arith_uint256::SetCompact decodes it,
//     to a value that is not flagged negative or overflowing, is not zero,
//     and is no easier than the network's proof-of-work limit; and the
//     header's hash must not exceed it.
//   - Checkpoint: the header at the checkpoint height must be the checkpoint
//     block, and a reorg may not take the checkpoint block off the chain.
//   - Difficulty floor: above the checkpoint, a header's work must be at
//     least a quarter of the average work of the 144 headers before it.
//
// The floor sits well below anything the network's difficulty algorithm can
// produce. The algorithm (daa.go) sets the next header's work to the work of
// the last 142 to 146 headers, times 600 seconds, divided by the time they
// took, with that time capped at 288 x 600 seconds. So the next header's
// work is never less than about 142/288 (just under half) of their average,
// and the floor keeps a further factor of two in hand. Each real mainnet
// header from 974194 to 977249 has between 0.795 and 1.361 times the
// average work of the 144 headers before it.
//
// A separate check (daa.go, observe.go) compares each header above the
// checkpoint with the exact difficulty the algorithm requires. It only
// counts and logs a difference; it never rejects a header.
//
// An operator can put the three rules above in observe mode ([bsv]
// header_rules_enforce = false, Store.SetRulesEnforced): a header that
// breaks one is then kept and counted under headers.rules in /status, so
// the store accepts what v3.6.2 accepted (legacyProofOfWork). It is an
// emergency switch for a rule that rejects a real header.

var (
	// ErrTargetOutOfRange: the header's compact target is flagged negative
	// or overflowing, decodes to zero, or is easier than the network's
	// proof-of-work limit.
	ErrTargetOutOfRange = errors.New("target out of range")

	// ErrCheckpointMismatch: a header at the checkpoint height is not the
	// checkpoint block, or a reorg would take the checkpoint block off the
	// chain.
	ErrCheckpointMismatch = errors.New("checkpoint mismatch")

	// ErrDifficultyFloor: the header's work is below a quarter of the
	// average work of the 144 headers before it.
	ErrDifficultyFloor = errors.New("work below the difficulty floor")
)

// The difficulty floor: a header's work must be at least the average of the
// floorWindow headers before it, divided by floorDivisor.
const (
	floorWindow  = 144
	floorDivisor = 4
)

// chainRules holds the network values the header rules use. A production
// store gets rulesFor(its network), mainnetRules() unless the node runs on
// testnet; only tests swap in other values, by assigning a store's rules
// field from a _test.go file, which no production build contains.
type chainRules struct {
	powLimit   *big.Int // easiest target a header may claim; never modified
	checkpoint checkpoint
	// fixed holds the network's further checkpoints (chainnet's Checkpoints,
	// ascending): blocks required at their heights, as checkpoint is, that do
	// not move the difficulty floor.
	fixed []checkpoint
	// daaHeight is the parent height from which the cw-144 difficulty
	// algorithm applies (consensus.daaHeight; GetNextWorkRequired in pow.cpp).
	daaHeight uint32
	// ruleFrom is the height above which the difficulty floor and the
	// difficulty check apply, together with the checkpoint height
	// (floorHeight).
	ruleFrom uint32
	// minDifficulty is consensus.fPowAllowMinDifficultyBlocks (testnet):
	// see mindiff.go.
	minDifficulty bool
	genesis       []byte // the 80-byte genesis header written at height 0
	scriptHeights scriptflag.ActivationHeights
}

type checkpoint struct {
	height uint32
	hash   chainhash.Hash
}

// checkpoints returns every block the rules require at its height: the
// checkpoint, then the further ones.
func (r *chainRules) checkpoints() []checkpoint {
	return append([]checkpoint{r.checkpoint}, r.fixed...)
}

// floorHeight is the height above which the difficulty floor and the
// difficulty check apply: above the checkpoint, and above ruleFrom.
func (r *chainRules) floorHeight() uint32 {
	if r.ruleFrom > r.checkpoint.height {
		return r.ruleFrom
	}
	return r.checkpoint.height
}

// rulesFor returns the header rules of one network, from its table in
// internal/chainnet.
//
// Mainnet's powLimit is consensus.powLimit, 2^224 - 1 ("00000000ffff...ff"
// in CMainParams, src/chainparams.cpp). Its compact form is 0x1d00ffff, and
// no compact value decodes to a number between 0xffff * 2^208 (what
// 0x1d00ffff decodes to) and the limit, so a target passes this limit
// exactly when it is no easier than 0x1d00ffff. Testnet's is the same.
//
// Mainnet checkpoint: block 976000, mined 2026-11-18. When it was chosen on
// 2026-11-26 the best chain ended at block 977268, so it was 1,268 blocks
// deep. Its hash was read from three independent sources, which agree:
//
//   - a public Anvil node's own synced header store:
//     GET https://node.example.com/chaintracks/v2/header/height/976000
//   - the public chaintracks service at arcade-us-1.bsvblockchain.tech:
//     GET https://arcade-us-1.bsvblockchain.tech/chaintracks/v2/header/height/976000
//   - WhatsOnChain:
//     GET https://api.whatsonchain.com/v1/bsv/main/block/height/976000
//
// The real-header test fixture (testdata/mainnet_974050_977249.bin) holds
// this block too, and TestRealHeadersPassEveryRule checks it hashes to this
// value.
//
// To refresh it, pick a block at least 1,000 below the current tip, read its
// hash from at least two independent sources as above, confirm they agree,
// and update the height and the hash in internal/chainnet and this comment.
// Pick a block no higher than the last one in the test fixture, or refresh
// the fixture the same way (two sources, byte-for-byte equal), since the
// tests read the checkpoint block from it. Then update the tests that depend
// on the checkpoint height, which fail loudly until they are moved with it:
//
//   - TestProductionStoresUseMainnetRules (rules_unit_test.go) checks the
//     height 976000;
//   - the forged-header, real-store and store-health tests
//     (rules_forged_test.go, rules_real_test.go, health_*_test.go) seed
//     stores around 976000 to 976500 and expect 976501 to be floor-checked
//     above the checkpoint, so a checkpoint at 976501 or higher breaks them;
//   - the forged header (forgedHeader976501, rules_fixture_test.go) carries
//     real proof of work built on block 976500, so moving those tests
//     higher also means mining a new forged header on the new parent.
//
// Testnet's checkpoint is its genesis block, which the store writes itself.
// Its further fixed blocks (chainnet.Params.Checkpoints, go-chaincfg v1.7.1's
// testnet checkpoints, 546 to 1730000) are required at their heights by the
// same rules (chainRules.fixed), so a chain that forks below one of them is
// refused when it reaches that height. They do not move the difficulty
// floor, which starts above the DAA height.
func rulesFor(n chainnet.Network) *chainRules {
	p := chainnet.For(n)
	limit, ok := new(big.Int).SetString(p.PowLimit, 16)
	if !ok {
		panic("chainnet: bad proof-of-work limit")
	}
	var fixed []checkpoint
	for _, cp := range p.Checkpoints {
		fixed = append(fixed, checkpoint{height: cp.Height, hash: *mustHash(cp.Hash)})
	}
	return &chainRules{
		powLimit:      limit,
		checkpoint:    checkpoint{height: p.Checkpoint.Height, hash: *mustHash(p.Checkpoint.Hash)},
		fixed:         fixed,
		daaHeight:     p.DAAHeight,
		ruleFrom:      p.RuleFrom,
		minDifficulty: p.MinDifficultyBlocks,
		genesis:       genesisHeader(p.Genesis),
		scriptHeights: p.ScriptHeights,
	}
}

// mainnetRules returns the rules of a mainnet store.
func mainnetRules() *chainRules { return rulesFor(chainnet.Mainnet) }

// The mainnet values the tests and ValidatePoW read, from the table.
var (
	mainnetPowLimit         = mainnetRules().powLimit
	mainnetCheckpointHeight = chainnet.For(chainnet.Mainnet).Checkpoint.Height
	mainnetCheckpointHash   = chainnet.For(chainnet.Mainnet).Checkpoint.Hash
	mainnetDAAHeight        = chainnet.For(chainnet.Mainnet).DAAHeight
)

// decodeCompact decodes a compact target exactly as the BSV node's
// arith_uint256::SetCompact does (src/arith_uint256.cpp), returning its
// negative and overflow flags. When overflow is false the value fits in 256
// bits, so it equals the node's 256-bit result.
func decodeCompact(bits uint32) (target *big.Int, negative, overflow bool) {
	size := bits >> 24
	word := bits & 0x007fffff
	target = new(big.Int)
	if size <= 3 {
		word >>= 8 * (3 - size)
		target.SetUint64(uint64(word))
	} else {
		target.SetUint64(uint64(word))
		target.Lsh(target, uint(8*(size-3)))
	}
	negative = word != 0 && bits&0x00800000 != 0
	overflow = word != 0 && (size > 34 || (word > 0xff && size > 33) || (word > 0xffff && size > 32))
	return target, negative, overflow
}

// checkTarget is the range check of CheckProofOfWork (src/pow.cpp): it
// rejects a compact target that SetCompact flags as negative or overflowing,
// that decodes to zero, or that is easier than powLimit. It returns the
// decoded target.
func checkTarget(bits uint32, powLimit *big.Int) (*big.Int, error) {
	target, negative, overflow := decodeCompact(bits)
	switch {
	case negative:
		return nil, fmt.Errorf("%w: bits 0x%08x encode a negative target", ErrTargetOutOfRange, bits)
	case overflow:
		return nil, fmt.Errorf("%w: bits 0x%08x overflow 256 bits", ErrTargetOutOfRange, bits)
	case target.Sign() == 0:
		return nil, fmt.Errorf("%w: bits 0x%08x encode a zero target", ErrTargetOutOfRange, bits)
	case target.Cmp(powLimit) > 0:
		return nil, fmt.Errorf("%w: bits 0x%08x are easier than the proof-of-work limit", ErrTargetOutOfRange, bits)
	}
	return target, nil
}

// checkProofOfWork ports CheckProofOfWork: the target range check, then the
// header's hash against its target. skipHash skips only the hash comparison;
// only NewTestStore sets it, for synthetic headers without real proof of work.
func checkProofOfWork(hdr *wire.BlockHeader, powLimit *big.Int, skipHash bool) error {
	target, err := checkTarget(hdr.Bits, powLimit)
	if err != nil {
		return err
	}
	if skipHash {
		return nil
	}
	hash := hdr.BlockHash()
	if hashToBig(hash[:]).Cmp(target) > 0 {
		return fmt.Errorf("hash %s exceeds target for bits 0x%08x", hash, hdr.Bits)
	}
	return nil
}

// legacyProofOfWork is the proof-of-work check the store applied before these
// rules (ValidatePoW in v3.6.2), which observe mode keeps enforcing: the
// target, decoded without the overflow and proof-of-work-limit checks, must
// be above zero, and the header's hash must not exceed it. skipHash skips
// only the hash comparison, as in checkProofOfWork.
func legacyProofOfWork(hdr *wire.BlockHeader, skipHash bool) error {
	target := compactToBig(hdr.Bits)
	if target.Sign() <= 0 {
		return fmt.Errorf("%w: bits 0x%08x encode a target of zero or below", ErrTargetOutOfRange, hdr.Bits)
	}
	if skipHash {
		return nil
	}
	hash := hdr.BlockHash()
	if hashToBig(hash[:]).Cmp(target) > 0 {
		return fmt.Errorf("hash %s exceeds target for bits 0x%08x", hash, hdr.Bits)
	}
	return nil
}

package headers

import (
	"errors"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// Synthetic headers above every testnet checkpoint and the DAA height, so
// the floor and the minimum-difficulty rule both apply. Each honest header
// claims 256 times the minimum work (bits 0x1c00ffff); a forged one claims
// the minimum (0x1d00ffff). A hash-skip store checks every rule but the hash
// comparison, so no header needs real proof of work.
const (
	futureTestFirst = 1_800_000
	honestBits      = 0x1c00ffff
	minimumBits     = 0x1d00ffff
)

// honestTip returns priorHeaders linked headers, 600 s apart, the last one
// timed tipTime.
func honestTip(tipTime int64) []*wire.BlockHeader {
	hdrs := make([]*wire.BlockHeader, 0, priorHeaders)
	prev := chainhash.Hash{}
	for i := 0; i < priorHeaders; i++ {
		hdr := wire.NewBlockHeader(1, &prev, &chainhash.Hash{byte(i)}, honestBits, uint32(i))
		hdr.Timestamp = time.Unix(tipTime-int64(priorHeaders-1-i)*targetSpacing, 0)
		hdrs = append(hdrs, hdr)
		prev = hdr.BlockHash()
	}
	return hdrs
}

func headerAfter(parent *wire.BlockHeader, bits uint32, seconds int64) *wire.BlockHeader {
	prev := parent.BlockHash()
	hdr := wire.NewBlockHeader(1, &prev, &chainhash.Hash{0xf0}, bits, uint32(seconds))
	hdr.Timestamp = time.Unix(parent.Timestamp.Unix()+seconds, 0)
	return hdr
}

func futureTestStore(t *testing.T, n chainnet.Network, tip []*wire.BlockHeader) *Store {
	t.Helper()
	s := openSeededStore(t, hashSkipStore, futureTestFirst, tip)
	s.rules = rulesFor(n)
	return s
}

// TestTestnetMinimumDifficultyExemptionIsBoundedByTheClock: 145 forged
// minimum-difficulty headers, each 1201 s after its parent, extend a synced
// testnet tip timed at the node's clock. Those timed at most two hours past
// the clock keep the exemption; the first one past it is held to the floor
// and refused, so the forged chain stops there, well inside the 144-block
// reorg limit. An honest minimum-difficulty header within the bound is
// accepted.
func TestTestnetMinimumDifficultyExemptionIsBoundedByTheClock(t *testing.T) {
	now := time.Now().Unix()
	tip := honestTip(now - 100)
	s := futureTestStore(t, chainnet.Testnet, tip)
	parent, accepted := tip[len(tip)-1], 0
	var refused error
	for i := 0; i < maxReorgDepth+1; i++ {
		hdr := headerAfter(parent, minimumBits, 2*targetSpacing+1)
		if err := s.AddHeaders(s.Tip()+1, []*wire.BlockHeader{hdr}); err != nil {
			if hdr.Timestamp.Unix() <= now+minDifficultyFutureBound {
				t.Fatalf("forged header %d, %d s past the clock, refused inside the bound: %v",
					i+1, hdr.Timestamp.Unix()-now, err)
			}
			refused = err
			break
		}
		if hdr.Timestamp.Unix() > time.Now().Unix()+minDifficultyFutureBound {
			t.Fatalf("forged header %d, %d s past the clock, kept the exemption", i+1, hdr.Timestamp.Unix()-now)
		}
		accepted++
		parent = hdr
	}
	if !errors.Is(refused, ErrDifficultyFloor) {
		t.Fatalf("%d of %d forged headers accepted; the first past the bound gave %v, want the difficulty floor",
			accepted, maxReorgDepth+1, refused)
	}
	if accepted == 0 || accepted > 6 || s.Tip() != futureTestFirst+uint32(len(tip))-1+uint32(accepted) {
		t.Fatalf("%d forged headers accepted (tip %d), want 1 to 6", accepted, s.Tip())
	}

	// An honest minimum-difficulty block of its own (not forged header 1): 30
	// minutes after the tip, its own merkle root, well inside the bound.
	honest := futureTestStore(t, chainnet.Testnet, tip)
	honestHdr := headerAfter(tip[len(tip)-1], minimumBits, 3*targetSpacing)
	honestHdr.MerkleRoot = chainhash.Hash{0x0b}
	if err := honest.AddHeaders(honest.Tip()+1, []*wire.BlockHeader{honestHdr}); err != nil {
		t.Fatalf("an honest minimum-difficulty header within the bound was refused: %v", err)
	}
}

// TestMainnetHeaderRulesIgnoreTheClock: mainnet header rules are what they
// were. A header of ordinary work timed ten hours past the clock is accepted,
// as before; a minimum-work header 1201 s after its parent breaks the floor
// whether it is timed inside the two-hour bound or past it.
func TestMainnetHeaderRulesIgnoreTheClock(t *testing.T) {
	now := time.Now().Unix()
	tip := honestTip(now - 100)
	s := futureTestStore(t, chainnet.Mainnet, tip)
	future := headerAfter(tip[len(tip)-1], honestBits, 10*60*60)
	if err := s.AddHeaders(s.Tip()+1, []*wire.BlockHeader{future}); err != nil {
		t.Fatalf("mainnet refused an ordinary header ten hours ahead: %v", err)
	}
	for _, ahead := range []int64{2*targetSpacing + 1, minDifficultyFutureBound + 3600} {
		s := futureTestStore(t, chainnet.Mainnet, tip)
		hdr := headerAfter(tip[len(tip)-1], minimumBits, ahead)
		if err := s.AddHeaders(s.Tip()+1, []*wire.BlockHeader{hdr}); !errors.Is(err, ErrDifficultyFloor) {
			t.Fatalf("mainnet, a minimum-work header %d s after its parent: %v, want the difficulty floor", ahead, err)
		}
	}
}

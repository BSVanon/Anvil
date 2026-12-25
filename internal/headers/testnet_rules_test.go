package headers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/libsv/go-p2p/wire"
)

// Real testnet headers for the testnet header-rule tests, copied byte for
// byte from the BSV Association's Teranode v0.16.1 module (Open BSV License),
// where they back its own testnet difficulty tests:
//
//   - testdata/testnet_0_547.bin is
//     services/blockchain/testdata/testnet_headers_0_547.bin: the 548
//     testnet headers from genesis (height 0) to height 547;
//   - testdata/testnet_1602530_1602710.bin is
//     test/testnet_headers_1602530_1602710.bin: the 181 testnet headers from
//     1602530 to 1602710. Teranode's test/testnet_headers_README.md says they
//     were downloaded from WhatsOnChain
//     (GET https://api.whatsonchain.com/v1/bsv/test/block/headers/1600001_1610000_headers.bin)
//     and that block 1602683 was mined 1208 seconds after 1602682 and claims
//     the minimum difficulty 0x1d00ffff, while 1602682 has 0x1a33c833.
//
// No network call is made here; the SHA-256 of each file is checked.
const (
	testnetGenesisFile    = "testdata/testnet_0_547.bin"
	testnetGenesisSHA256  = "8a6ba287b6a64cff223c4ffadccce85f8af292ad2a13b1427f20534083f9100e"
	testnetMinDiffFile    = "testdata/testnet_1602530_1602710.bin"
	testnetMinDiffSHA256  = "bb0f4db69dd334354cc4a59912e94549dffe1437ad16f373c525f85959f776c1"
	testnetMinDiffFirst   = 1602530
	testnetMinDiffBlock   = 1602683
	testnetCheckpoint546  = "000000002a936ca763904c3c35fce2f3556c559c0214345d31b1bcebf76acb70" // go-chaincfg v1.7.1 TestNetParams
	testnetMinDiffBits    = 0x1d00ffff
	testnetNormalBits1682 = 0x1a33c833
)

func loadTestnetChain(t testing.TB, file, sum string, first uint32) *realChain {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	if got := sha256.Sum256(raw); hex.EncodeToString(got[:]) != sum || len(raw)%80 != 0 {
		t.Fatalf("fixture %s: SHA-256 %x, %d bytes", file, got, len(raw))
	}
	c := &realChain{first: first}
	for i := 0; i < len(raw)/80; i++ {
		var hdr wire.BlockHeader
		if err := hdr.Deserialize(bytes.NewReader(raw[i*80 : (i+1)*80])); err != nil {
			t.Fatalf("fixture header %d: %v", i, err)
		}
		c.hdrs = append(c.hdrs, &hdr)
	}
	return c
}

// TestTestnetHeadersValidateFromGenesis: a testnet store starts from the
// testnet genesis block, and the first 547 real testnet headers pass every
// rule with real proof of work.
func TestTestnetHeadersValidateFromGenesis(t *testing.T) {
	c := loadTestnetChain(t, testnetGenesisFile, testnetGenesisSHA256, 0)
	var genesis bytes.Buffer
	if err := c.at(0).Serialize(&genesis); err != nil {
		t.Fatal(err)
	}
	if got := c.at(0).BlockHash(); got.String() != chainnet.For(chainnet.Testnet).Genesis.Hash {
		t.Fatalf("fixture genesis is %s", got)
	}
	s, err := NewStoreForNetwork(t.TempDir(), chainnet.Testnet)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	stored, err := s.HeaderAtHeight(0)
	if err != nil || !bytes.Equal(stored, genesis.Bytes()) {
		t.Fatalf("store genesis %x (%v), want the recorded testnet genesis", stored, err)
	}
	if err := s.AddHeaders(1, c.span(1, c.last())); err != nil {
		t.Fatalf("add real testnet headers: %v", err)
	}
	if s.Tip() != 547 {
		t.Fatalf("tip %d, want 547", s.Tip())
	}
	if h, err := s.HashAtHeight(546); err != nil || h.String() != testnetCheckpoint546 {
		t.Fatalf("height 546 is %v (%v), go-chaincfg's testnet checkpoint is %s", h, err, testnetCheckpoint546)
	}
	if st := s.CheckpointStatus(); st.Height != 546 || st.Hash != testnetCheckpoint546 || st.OK == nil || !*st.OK {
		t.Fatalf("checkpoint status %+v, want the highest fixed checkpoint reached (546), matched", st)
	}
}

// TestTestnetMinimumDifficultyRule runs the testnet rules over 181 real
// headers around the minimum-difficulty block 1602683: every header passes
// the floor or falls under the minimum-difficulty rule, and the difficulty
// algorithm with the testnet branch gives the bits of every header with 147
// before it, the minimum-difficulty block included. Without the branch
// (mainnet's rules at testnet's heights) that block breaks the floor and
// differs from the algorithm.
func TestTestnetMinimumDifficultyRule(t *testing.T) {
	c := loadTestnetChain(t, testnetMinDiffFile, testnetMinDiffSHA256, testnetMinDiffFirst)
	if c.at(testnetMinDiffBlock).Bits != testnetMinDiffBits || c.at(testnetMinDiffBlock-1).Bits != testnetNormalBits1682 {
		t.Fatalf("fixture bits 0x%08x, 0x%08x", c.at(testnetMinDiffBlock-1).Bits, c.at(testnetMinDiffBlock).Bits)
	}
	r := rulesFor(chainnet.Testnet)
	noBranch := *r
	noBranch.minDifficulty = false
	win := newRuleWindow(c.first, len(c.hdrs))
	var daaChecked, minDiff int
	for i, hdr := range c.hdrs {
		h := c.first + uint32(i)
		if err := checkProofOfWork(hdr, r.powLimit, false); err != nil {
			t.Fatalf("height %d: %v", h, err)
		}
		if i > 0 && hdr.PrevBlock != c.hdrs[i-1].BlockHash() {
			t.Fatalf("height %d does not link", h)
		}
		work, ts := WorkForHeader(hdr), hdr.Timestamp.Unix()
		exempt := win.minDifficultyBlock(h, ts, r)
		if exempt {
			minDiff++
		}
		if !exempt {
			if err := win.checkFloor(h, work); err != nil {
				t.Fatalf("height %d: %v", h, err)
			}
		}
		if want, ok := win.expectedBitsAt(h, ts, r); ok {
			daaChecked++
			if want != hdr.Bits {
				t.Errorf("height %d: bits 0x%08x, the testnet algorithm gives 0x%08x", h, hdr.Bits, want)
			}
		}
		if h == testnetMinDiffBlock {
			if !exempt {
				t.Fatal("block 1602683 is not under the minimum-difficulty rule")
			}
			if win.minDifficultyBlock(h, ts, &noBranch) {
				t.Fatal("the rule applied with minDifficulty off")
			}
			if !errors.Is(win.checkFloor(h, work), ErrDifficultyFloor) {
				t.Fatal("block 1602683 passes the floor without the testnet branch")
			}
			if want, ok := win.expectedBitsAt(h, ts, &noBranch); !ok || want == hdr.Bits {
				t.Fatalf("without the branch the algorithm gives 0x%08x (%v)", want, ok)
			}
		}
		win.push(ts, work)
	}
	// Every header with 147 before it is checked, and so is each
	// minimum-difficulty block with its parent in the window.
	if daaChecked < len(c.hdrs)-priorHeaders || minDiff == 0 {
		t.Fatalf("checked %d headers, %d minimum-difficulty", daaChecked, minDiff)
	}
}

// TestTestnetStoreTakesMinimumDifficultyBlock: a testnet store already
// holding 1602530 to 1602682 takes the real headers after it, the
// minimum-difficulty block first, and its difficulty check finds no
// difference; the same store with the testnet branch off refuses the block.
func TestTestnetStoreTakesMinimumDifficultyBlock(t *testing.T) {
	c := loadTestnetChain(t, testnetMinDiffFile, testnetMinDiffSHA256, testnetMinDiffFirst)
	for _, branch := range []bool{true, false} {
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, testnetMinDiffBlock-1))
		s.rules = rulesFor(chainnet.Testnet)
		s.rules.minDifficulty = branch
		err := s.AddHeaders(testnetMinDiffBlock, c.span(testnetMinDiffBlock, c.last()))
		if !branch {
			if !errors.Is(err, ErrDifficultyFloor) {
				t.Fatalf("without the branch: %v, want the difficulty floor", err)
			}
			continue
		}
		if err != nil || s.Tip() != c.last() {
			t.Fatalf("add: %v, tip %d", err, s.Tip())
		}
		if st := s.DifficultyCheck(); st.Checked != uint64(c.last()-testnetMinDiffBlock+1) || st.Mismatches != 0 {
			t.Fatalf("difficulty check %+v", st)
		}
	}
}

// TestHeadersRefuseTheOtherNetwork: a mainnet header does not attach to a
// testnet store and the reverse, and a store holding one network's genesis
// refuses to open as the other's.
func TestHeadersRefuseTheOtherNetwork(t *testing.T) {
	main := loadRealChain(t)
	test := loadTestnetChain(t, testnetGenesisFile, testnetGenesisSHA256, 0)

	testDir := t.TempDir()
	ts, err := NewStoreForNetwork(testDir, chainnet.Testnet)
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.AddHeaders(1, main.span(main.first, main.first)); err == nil {
		t.Fatal("a testnet store took a mainnet header")
	}
	if ts.Tip() != 0 {
		t.Fatalf("testnet tip moved to %d", ts.Tip())
	}
	_ = ts.Close()

	mainDir := t.TempDir()
	ms, err := NewStoreForNetwork(mainDir, chainnet.Mainnet)
	if err != nil {
		t.Fatal(err)
	}
	if err := ms.AddHeaders(1, test.span(1, 10)); err == nil {
		t.Fatal("a mainnet store took testnet headers")
	}
	_ = ms.Close()

	if _, err := NewStoreForNetwork(testDir, chainnet.Mainnet); !errors.Is(err, ErrWrongNetwork) {
		t.Fatalf("mainnet open of a testnet store: %v", err)
	}
	if _, err := NewStoreForNetwork(mainDir, chainnet.Testnet); !errors.Is(err, ErrWrongNetwork) {
		t.Fatalf("testnet open of a mainnet store: %v", err)
	}
}

// TestStoreReportsItsNetworksActivationHeights: go-sdk's spv.Verify reads
// the chain tracker's activation heights, so a testnet store must report
// testnet's and a mainnet store mainnet's.
func TestStoreReportsItsNetworksActivationHeights(t *testing.T) {
	for _, n := range chainnet.Networks() {
		s, err := NewStoreForNetwork(t.TempDir(), n)
		if err != nil {
			t.Fatal(err)
		}
		if s.ActivationHeights() != chainnet.For(n).ScriptHeights {
			t.Fatalf("%s store reports %+v", n, s.ActivationHeights())
		}
		_ = s.Close()
	}
}

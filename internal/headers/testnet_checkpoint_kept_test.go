package headers

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// forgedTestnetChainBits is forgedTestnetChain with a chosen compact target.
func forgedTestnetChainBits(parent chainhash.Hash, from uint32, n int, bits uint32) []*wire.BlockHeader {
	hdrs := make([]*wire.BlockHeader, 0, n)
	for i := 0; i < n; i++ {
		h := from + uint32(i)
		root := chainhash.Hash{0xe1, byte(h), byte(h >> 8), byte(h >> 16)}
		hdr := wire.NewBlockHeader(1, &parent, &root, bits, 0)
		hdr.Timestamp = time.Unix(1296688602+int64(h)*600+7, 0)
		hdrs = append(hdrs, hdr)
		parent = hdr.BlockHash()
	}
	return hdrs
}

// TestTestnetReorgCannotDropAFixedCheckpoint: the real testnet headers 0 to
// 547 (block 546 is the first fixed checkpoint), then forged ones to 600. A
// heavier competing chain forking at 500 and ending at 545 would take block
// 546 off the chain, so ReorgTo refuses it at 546. This pins the loop over
// every checkpoint in checkCheckpointKept (window.go), not only the first.
func TestTestnetReorgCannotDropAFixedCheckpoint(t *testing.T) {
	c := loadTestnetChain(t, testnetGenesisFile, testnetGenesisSHA256, 0)
	s, err := NewStoreForNetwork(t.TempDir(), chainnet.Testnet)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.AddHeaders(1, c.span(1, c.last())); err != nil {
		t.Fatalf("real headers: %v", err)
	}
	s.skipPoW = true // the forged headers have no proof of work
	if err := s.AddHeaders(c.last()+1, forgedTestnetChain(c.at(c.last()).BlockHash(), c.last()+1, 600-int(c.last()))); err != nil {
		t.Fatalf("forged headers to 600: %v", err)
	}
	if s.Tip() != 600 {
		t.Fatalf("tip %d, want 600", s.Tip())
	}
	fork := forgedTestnetChainBits(c.at(500).BlockHash(), 501, 45, 0x1c00ffff)
	adopted, forkHeight, err := s.ReorgTo(fork)
	if adopted || !errors.Is(err, ErrCheckpointMismatch) || !strings.Contains(err.Error(), "would drop checkpoint") ||
		!strings.Contains(err.Error(), "at height 546") {
		t.Fatalf("heavier fork ending at 545: adopted=%v fork=%d err=%v, want the refusal naming checkpoint 546", adopted, forkHeight, err)
	}
	if s.Tip() != 600 {
		t.Fatalf("tip %d after the refused reorg, want 600", s.Tip())
	}
}

// TestTestnetStatusSeesAWrongBlockAtAFixedCheckpoint: a testnet store that
// holds the wrong block at 546 (kept in observe mode, header_rules_enforce =
// false) reports a checkpoint mismatch at 546, not a match at the genesis
// block, and a store with the real block 546 reports a match there.
func TestTestnetStatusSeesAWrongBlockAtAFixedCheckpoint(t *testing.T) {
	logs := captureLog(t)
	genesis, err := chainhash.NewHashFromStr(chainnet.For(chainnet.Testnet).Genesis.Hash)
	if err != nil {
		t.Fatal(err)
	}
	s := newForgedTestnetStore(t)
	s.SetRulesEnforced(false)
	if err := s.AddHeaders(1, forgedTestnetChain(*genesis, 1, 546)); err != nil {
		t.Fatalf("observe mode keeps the wrong block at 546: %v", err)
	}
	if s.Tip() != 546 {
		t.Fatalf("tip %d, want 546", s.Tip())
	}
	st := s.CheckpointStatus()
	if st.State != CheckpointMismatch || st.OK == nil || *st.OK || st.Height != 546 ||
		st.Hash != testnetCheckpoint546 || st.StoredHash == "" || st.StoredHash == testnetCheckpoint546 {
		t.Fatalf("status %+v, want a mismatch at 546", st)
	}
	if got := strings.Count(logs.String(), logCheckpointMismatch); got != 1 {
		t.Fatalf("the mismatch was logged %d times, want 1:\n%s", got, logs)
	}

	c := loadTestnetChain(t, testnetGenesisFile, testnetGenesisSHA256, 0)
	good, err := NewStoreForNetwork(t.TempDir(), chainnet.Testnet)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = good.Close() }()
	if st := good.CheckpointStatus(); st.State != CheckpointMatch || st.Height != 0 {
		t.Fatalf("fresh testnet store: %+v, want a match at the genesis block", st)
	}
	if err := good.AddHeaders(1, c.span(1, c.last())); err != nil {
		t.Fatal(err)
	}
	if st := good.CheckpointStatus(); st.State != CheckpointMatch || st.OK == nil || !*st.OK || st.Height != 546 || st.Hash != testnetCheckpoint546 {
		t.Fatalf("real headers to 547: %+v, want a match at 546", st)
	}
}

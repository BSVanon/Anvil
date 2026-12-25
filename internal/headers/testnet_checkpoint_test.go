package headers

import (
	"errors"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// forgedTestnetChain returns n headers at heights from+0 .. from+n-1 that
// link onto parent and claim the easiest allowed target (0x1d00ffff), as a
// chain of minimum-difficulty-only headers would. They carry no real proof of
// work, so a test store that skips the hash comparison takes them.
func forgedTestnetChain(parent chainhash.Hash, from uint32, n int) []*wire.BlockHeader {
	hdrs := make([]*wire.BlockHeader, 0, n)
	for i := 0; i < n; i++ {
		h := from + uint32(i)
		root := chainhash.Hash{0xf0, byte(h), byte(h >> 8), byte(h >> 16)}
		hdr := wire.NewBlockHeader(1, &parent, &root, 0x1d00ffff, 0)
		hdr.Timestamp = time.Unix(1296688602+int64(h)*600, 0)
		hdrs = append(hdrs, hdr)
		parent = hdr.BlockHash()
	}
	return hdrs
}

func newForgedTestnetStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStoreForNetwork(t.TempDir(), chainnet.Testnet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.skipPoW = true // the forged headers have no proof of work
	return s
}

// TestTestnetStoreRefusesAForgedChainBelowACheckpoint: a fresh testnet store
// takes no chain that forks from genesis and has the wrong block at height
// 546 (go-chaincfg's first testnet checkpoint), even though every header
// claims a valid target. The refusal is exactly at the checkpoint height: the
// same chain stopped one header short is kept, which is the limit the
// operator doc names. The real recorded headers 0 to 547 pass (checked in
// TestTestnetHeadersValidateFromGenesis, whose store now enforces block 546).
func TestTestnetStoreRefusesAForgedChainBelowACheckpoint(t *testing.T) {
	genesis := chainhash.Hash{}
	if h, err := chainhash.NewHashFromStr(chainnet.For(chainnet.Testnet).Genesis.Hash); err != nil {
		t.Fatal(err)
	} else {
		genesis = *h
	}
	s := newForgedTestnetStore(t)
	err := s.AddHeaders(1, forgedTestnetChain(genesis, 1, 546))
	if !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("a forged chain through height 546: %v, want the checkpoint refusal", err)
	}
	if s.Tip() != 0 {
		t.Fatalf("tip %d after the refused chain", s.Tip())
	}

	short := newForgedTestnetStore(t)
	if err := short.AddHeaders(1, forgedTestnetChain(genesis, 1, 545)); err != nil || short.Tip() != 545 {
		t.Fatalf("a forged chain one header short of the checkpoint: %v, tip %d", err, short.Tip())
	}
}

// TestTestnetCheckpointAboveTheRecordedHeaders: the real headers to 547, then
// forged ones to height 100000, are refused at the 100000 checkpoint: the
// later checkpoints bind too, not only the first. The real headers are the
// recorded testnet ones, with real proof of work.
func TestTestnetCheckpointAboveTheRecordedHeaders(t *testing.T) {
	if testing.Short() {
		t.Skip("adds 99,453 forged headers")
	}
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
	forged := forgedTestnetChain(c.at(c.last()).BlockHash(), c.last()+1, 100000-int(c.last()))
	err = s.AddHeaders(c.last()+1, forged)
	if !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("a forged chain through height 100000: %v, want the checkpoint refusal", err)
	}
	if s.Tip() != c.last() {
		t.Fatalf("tip %d after the refused chain", s.Tip())
	}
}

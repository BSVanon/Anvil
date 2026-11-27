package headers

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/syndtr/goleveldb/leveldb"
)

// Real mainnet headers for the header-rule tests.
//
// testdata/mainnet_974050_977249.bin holds the 3,200 consecutive mainnet
// block headers from height 974050 to height 977249 inclusive, as raw 80-byte
// headers concatenated in height order (256,000 bytes). They were fetched on
// 2026-11-26 with read-only public GETs, in chunks of 500 headers, from two
// independent sources:
//
//	GET https://anvil.sendbsv.com/chaintracks/v2/headers.bin?height=H&count=C
//	GET https://arcade-us-1.bsvblockchain.tech/chaintracks/v2/headers?height=H&count=C
//
// The two sources returned the same bytes for every header, and each header's
// prev hash is the hash of the header before it. The checkpoint block
// (976000) is inside the range. loadRealChain checks the file's SHA-256.
const (
	fixtureFile   = "testdata/mainnet_974050_977249.bin"
	fixtureFirst  = 974050
	fixtureCount  = 3200
	fixtureSHA256 = "51c37ae3a69f46d947c44bace27b2fbadf29353a0705b3cbf31523514c2d1300"
)

// forgedHeader976501 is a header with valid proof of work at the network's
// easiest difficulty (bits 0x1d00ffff) on top of real block 976500: version
// 0x20000000, merkle root sha256("forged header: valid proof of work at the
// network minimum difficulty"), time 600 seconds after block 976500, and a
// nonce found by brute force. Its hash is forgedHash976501. The 144 real
// blocks before it average about 3.4e10 times its work.
const (
	forgedHeader976501 = "0000002015b33105693494d97bf6e21d6205789780f951a9829104120000000000000000" +
		"c5e5c08c459fa49e47381c5f92939ab25e94e96413903750a6db4693f608f8d01fbe016bffff001d04691353"
	forgedHash976501 = "000000007059ee9bd7fc21e6232ea862869ad8c764bad13305e2414aa7599765"
)

type realChain struct {
	first uint32
	hdrs  []*wire.BlockHeader
}

func (c *realChain) at(h uint32) *wire.BlockHeader { return c.hdrs[h-c.first] }
func (c *realChain) last() uint32                  { return c.first + uint32(len(c.hdrs)) - 1 }

// span returns the real headers from lo to hi inclusive.
func (c *realChain) span(lo, hi uint32) []*wire.BlockHeader { return c.hdrs[lo-c.first : hi-c.first+1] }

func loadRealChain(t testing.TB) *realChain {
	t.Helper()
	raw, err := os.ReadFile(fixtureFile)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	if len(raw) != fixtureCount*80 {
		t.Fatalf("fixture is %d bytes, want %d", len(raw), fixtureCount*80)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != fixtureSHA256 {
		t.Fatalf("fixture SHA-256 is %x, want %s", sum, fixtureSHA256)
	}
	c := &realChain{first: fixtureFirst}
	for i := 0; i < fixtureCount; i++ {
		var hdr wire.BlockHeader
		if err := hdr.Deserialize(bytes.NewReader(raw[i*80 : (i+1)*80])); err != nil {
			t.Fatalf("fixture header %d: %v", i, err)
		}
		c.hdrs = append(c.hdrs, &hdr)
	}
	return c
}

func forgedHeader(t testing.TB) *wire.BlockHeader {
	t.Helper()
	raw, err := hex.DecodeString(forgedHeader976501)
	if err != nil || len(raw) != 80 {
		t.Fatalf("decode forged header: %v (%d bytes)", err, len(raw))
	}
	var hdr wire.BlockHeader
	if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	if got := hdr.BlockHash(); got.String() != forgedHash976501 {
		t.Fatalf("forged header hashes to %s, want %s", got, forgedHash976501)
	}
	return &hdr
}

// relinked returns copies of hdrs, each with its merkle root changed by tag
// and its prev hash set to the copy before it (the first to prev): a branch
// with the same bits and times as hdrs but different hashes. It has no valid
// proof of work, so only a store that skips the hash comparison accepts it.
func relinked(prev chainhash.Hash, hdrs []*wire.BlockHeader, tag byte) []*wire.BlockHeader {
	out := make([]*wire.BlockHeader, 0, len(hdrs))
	for _, h := range hdrs {
		c := *h
		c.PrevBlock = prev
		c.MerkleRoot[0] ^= tag
		out = append(out, &c)
		prev = c.BlockHash()
	}
	return out
}

// withBits returns a branch of n headers on prev, each claiming bits.
func withBits(prev chainhash.Hash, n int, bits uint32, tmpl *wire.BlockHeader) []*wire.BlockHeader {
	out := make([]*wire.BlockHeader, 0, n)
	for i := 0; i < n; i++ {
		c := *tmpl
		c.PrevBlock = prev
		c.Bits = bits
		c.Nonce = uint32(i)
		out = append(out, &c)
		prev = c.BlockHash()
	}
	return out
}

type storeKind int

const (
	productionStore storeKind = iota // NewStore: every rule, real proof of work
	hashSkipStore                    // NewTestStore: every rule but the hash comparison
)

// openSeededStore returns a store, opened with NewStore or NewTestStore, that
// already holds hdrs at heights from, from+1, ...: they are written straight
// into its LevelDB under the keys AddHeaders writes, with no rule applied,
// standing in for headers the store synced earlier, and then the store is
// closed and reopened, so it starts from them as an existing store does. The
// last header is the tip; the stored work is the work of hdrs. Heights between
// genesis and from stay empty, except the heights SyncWith's locator reads,
// which hold copies of the genesis header (under "h:" keys only) so SyncWith
// can build its locator; the header rules read only the 147 heights below a
// batch, all of which a test seeds with real headers.
func openSeededStore(t *testing.T, kind storeKind, from uint32, hdrs []*wire.BlockHeader) *Store {
	t.Helper()
	dir := t.TempDir()
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	batch := new(leveldb.Batch)
	work := new(big.Int)
	for i, hdr := range hdrs {
		var buf bytes.Buffer
		if err := hdr.Serialize(&buf); err != nil {
			t.Fatal(err)
		}
		h := from + uint32(i)
		hash := hdr.BlockHash()
		hb := make([]byte, 4)
		binary.BigEndian.PutUint32(hb, h)
		batch.Put(heightToKey(prefixHeader, h), buf.Bytes())
		batch.Put(append(append([]byte{}, prefixHash...), hash[:]...), hb)
		batch.Put(heightToKey(prefixMerkle, h), hdr.MerkleRoot[:])
		work.Add(work, WorkForHeader(hdr))
	}
	tip := from + uint32(len(hdrs)) - 1
	for _, h := range locatorHeights(tip) {
		if h > 0 && h < from {
			batch.Put(heightToKey(prefixHeader, h), genesisHeaderBytes)
		}
	}
	tb := make([]byte, 4)
	binary.BigEndian.PutUint32(tb, tip)
	batch.Put(keyTip, tb)
	batch.Put(keyWork, work.Bytes())
	if err := s.db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	open := NewStore
	if kind == hashSkipStore {
		open = NewTestStore
	}
	s, err = open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.Tip() != tip {
		t.Fatalf("seeded store tip %d, want %d", s.Tip(), tip)
	}
	return s
}

// locatorHeights lists the heights buildLocator reads for a store at tip.
func locatorHeights(tip uint32) []uint32 {
	var out []uint32
	step, height := uint32(1), tip
	for i := 0; i < 32; i++ {
		out = append(out, height)
		if height == 0 {
			break
		}
		if i >= 10 {
			step *= 2
		}
		if height <= step {
			height = 0
		} else {
			height -= step
		}
	}
	return out
}

// serveSparse is serveChain for a peer that serves only some heights: the
// given headers, keyed by height, with the highest as its tip.
func serveSparse(t *testing.T, byHeight map[uint32]*wire.BlockHeader) *httptest.Server {
	t.Helper()
	var tip uint32
	for h := range byHeight {
		if h > tip {
			tip = h
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/headers/tip"):
			_, _ = w.Write([]byte(`{"height":` + strconv.FormatUint(uint64(tip), 10) + `}`))
		case strings.HasPrefix(r.URL.Path, "/headers/range"):
			from, _ := strconv.ParseUint(r.URL.Query().Get("from"), 10, 32)
			count, _ := strconv.ParseUint(r.URL.Query().Get("count"), 10, 32)
			var body bytes.Buffer
			for h := from; h < from+count; h++ {
				hdr, ok := byHeight[uint32(h)]
				if !ok {
					http.Error(w, "height not served", http.StatusBadRequest)
					return
				}
				_ = hdr.Serialize(&body)
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(body.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// regtestPowLimit is the regtest proof-of-work limit, 2^255 - 1, used with
// testRules for synthetic chains cheap enough to mine in a test.
var regtestPowLimit = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(1))

// testRules returns rules for synthetic chains: the regtest proof-of-work
// limit, the given checkpoint, and the difficulty algorithm from height 0.
// Tests install them by assigning a store's unexported rules field; nothing
// outside _test.go files does.
func testRules(cp checkpoint) *chainRules {
	return &chainRules{powLimit: regtestPowLimit, checkpoint: cp, daaHeight: 0}
}

// mineChain mines n headers on prev, each claiming bits, with times
// start, start+spacing, ... It finds real proof of work, so bits must be
// easy (0x2000ffff takes about 256 attempts a header).
func mineChain(t testing.TB, prev chainhash.Hash, n int, bits uint32, start, spacing int64, tag byte) []*wire.BlockHeader {
	t.Helper()
	target, _, _ := decodeCompact(bits)
	merkle := chainhash.Hash{tag}
	out := make([]*wire.BlockHeader, 0, n)
	for i := 0; i < n; i++ {
		hdr := wire.NewBlockHeader(0x20000000, &prev, &merkle, bits, 0)
		hdr.Timestamp = time.Unix(start+int64(i)*spacing, 0)
		for {
			hash := hdr.BlockHash()
			if hashToBig(hash[:]).Cmp(target) <= 0 {
				break
			}
			hdr.Nonce++
			if hdr.Nonce == 0 {
				t.Fatal("nonce space exhausted")
			}
		}
		out = append(out, hdr)
		prev = hdr.BlockHash()
	}
	return out
}

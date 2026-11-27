package headers

import (
	"errors"
	"math/big"
	"math/rand"
	"strings"
	"testing"

	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// TestDecodeCompactMatchesNode: decodeCompact against every SetCompact case
// in the BSV node's own tests (setcompact_test and bignum_SetCompact in
// src/test/arith_uint256_tests.cpp, at the commit daa.go cites). The node's
// value is its 256-bit result, so the comparison is mod 2^256; for the cases
// the node flags as overflowing, the header rules reject the bits anyway.
func TestDecodeCompactMatchesNode(t *testing.T) {
	for _, tc := range []struct {
		bits          uint32
		hex           string
		neg, overflow bool
	}{
		{0x00000000, "0", false, false},
		{0x00123456, "0", false, false},
		{0x01003456, "0", false, false},
		{0x02000056, "0", false, false},
		{0x03000000, "0", false, false},
		{0x04000000, "0", false, false},
		{0x00923456, "0", false, false},
		{0x01803456, "0", false, false},
		{0x02800056, "0", false, false},
		{0x03800000, "0", false, false},
		{0x04800000, "0", false, false},
		{0x01123456, "12", false, false},
		{0x01fedcba, "7e", true, false},
		{0x02123456, "1234", false, false},
		{0x03123456, "123456", false, false},
		{0x04123456, "12345600", false, false},
		{0x04923456, "12345600", true, false},
		{0x05009234, "92340000", false, false},
		{0x20123456, "1234560000000000000000000000000000000000000000000000000000000000", false, false},
		{0x21123456, "3456000000000000000000000000000000000000000000000000000000000000", false, true},
		{0x01923456, "12", true, false},
		{0x02923456, "1234", true, false},
		{0x03923456, "123456", true, false},
		{0x20923456, "1234560000000000000000000000000000000000000000000000000000000000", true, false},
		{0x21923456, "3456000000000000000000000000000000000000000000000000000000000000", true, true},
	} {
		v, neg, ovf := decodeCompact(tc.bits)
		want, _ := new(big.Int).SetString(tc.hex, 16)
		if got := new(big.Int).And(v, mask256); got.Cmp(want) != 0 || neg != tc.neg || ovf != tc.overflow {
			t.Errorf("bits 0x%08x: value %x negative %v overflow %v; the node gives %s, %v, %v",
				tc.bits, got, neg, ovf, tc.hex, tc.neg, tc.overflow)
		}
	}
	// bignum_SetCompact checks only the flags for this one.
	if _, neg, ovf := decodeCompact(0xff123456); neg || !ovf {
		t.Errorf("bits 0xff123456: negative %v overflow %v, want false, true", neg, ovf)
	}
}

// TestDecodeCompactFlags: SetCompact's overflow flag is set exactly when the
// value does not fit in 256 bits, and its negative flag exactly when the sign
// bit is set on a nonzero value, at every size, at the words where the
// overflow conditions change, and at random words.
func TestDecodeCompactFlags(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	edges := []uint32{0, 1, 0xff, 0x100, 0xffff, 0x10000, 0x7fffff}
	for size := uint32(0); size <= 0xff; size++ {
		words := append([]uint32{}, edges...)
		for i := 0; i < 8; i++ {
			words = append(words, uint32(rng.Intn(0x800000)))
		}
		for _, word := range words {
			for _, sign := range []uint32{0, 0x00800000} {
				bits := size<<24 | sign | word
				v, neg, ovf := decodeCompact(bits)
				if ovf != (v.BitLen() > 256) {
					t.Fatalf("bits 0x%08x: overflow %v for a %d-bit value", bits, ovf, v.BitLen())
				}
				if neg != (sign != 0 && v.Sign() != 0) {
					t.Fatalf("bits 0x%08x: negative %v", bits, neg)
				}
			}
		}
	}
}

// TestCheckTarget: the range check of CheckProofOfWork at the mainnet and
// regtest limits. No compact value decodes to a number between 0x1d00ffff's
// and the mainnet limit, so 0x1d010000 (2^224) is the easiest value above it.
func TestCheckTarget(t *testing.T) {
	if v, _, _ := decodeCompact(0x1d010000); v.Cmp(new(big.Int).Add(mainnetPowLimit, big.NewInt(1))) != 0 {
		t.Fatalf("0x1d010000 decodes to %x, want 2^224", v)
	}
	for _, tc := range []struct {
		bits  uint32
		limit *big.Int
		why   string // "" when accepted
	}{
		{0x1d00ffff, mainnetPowLimit, ""},
		{0x1d010000, mainnetPowLimit, "easier than the proof-of-work limit"},
		{0x1c7fffff, mainnetPowLimit, ""},
		{0x1e00ffff, mainnetPowLimit, "easier than the proof-of-work limit"},
		{0x1e0000ff, mainnetPowLimit, ""}, // not in normal form, but within the limit: the node accepts it too
		{0x18207256, mainnetPowLimit, ""},
		{0x03000001, mainnetPowLimit, ""},
		{0x1d80ffff, mainnetPowLimit, "negative"},
		{0x1d800000, mainnetPowLimit, "zero"}, // sign bit on a zero word: zero, not negative
		{0x00000000, mainnetPowLimit, "zero"},
		{0x01003456, mainnetPowLimit, "zero"},
		{0x2100ffff, mainnetPowLimit, "easier than the proof-of-work limit"},
		{0x22000001, mainnetPowLimit, "easier than the proof-of-work limit"}, // 2^248: fits, so not overflow
		{0x2101ffff, mainnetPowLimit, "overflow"},
		{0xff123456, mainnetPowLimit, "overflow"},
		{0x207fffff, regtestPowLimit, ""},
		{0x2100ffff, regtestPowLimit, "easier than the proof-of-work limit"},
		{0x20800000, regtestPowLimit, "zero"},
	} {
		_, err := checkTarget(tc.bits, tc.limit)
		switch {
		case tc.why == "" && err != nil:
			t.Errorf("bits 0x%08x: %v, want accepted", tc.bits, err)
		case tc.why != "" && (!errors.Is(err, ErrTargetOutOfRange) || !strings.Contains(err.Error(), tc.why)):
			t.Errorf("bits 0x%08x: err = %v, want ErrTargetOutOfRange (%s)", tc.bits, err, tc.why)
		}
	}
}

// TestGetCompactMatchesNode: getCompact against the GetCompact cases of the
// node's bignum_SetCompact test (the non-negative ones), and the two limits.
func TestGetCompactMatchesNode(t *testing.T) {
	for _, tc := range []struct {
		v    *big.Int
		bits uint32
	}{
		{big.NewInt(0), 0},
		{big.NewInt(0x12), 0x01120000},
		{big.NewInt(0x80), 0x02008000},
		{big.NewInt(0x1234), 0x02123400},
		{big.NewInt(0x123456), 0x03123456},
		{big.NewInt(0x12345600), 0x04123456},
		{big.NewInt(0x92340000), 0x05009234},
		{new(big.Int).Lsh(big.NewInt(0x123456), 232), 0x20123456},
		{mainnetPowLimit, 0x1d00ffff},
		{regtestPowLimit, 0x207fffff},
	} {
		if got := getCompact(tc.v); got != tc.bits {
			t.Errorf("getCompact(%x) = 0x%08x, want 0x%08x", tc.v, got, tc.bits)
		}
	}
}

// TestCompactRoundTrip: for random values below 2^256, getCompact gives a
// compact that decodes, unflagged, to the value with only its low bytes
// dropped, and encoding that again gives the same compact.
func TestCompactRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for i := 0; i < 20000; i++ {
		v := new(big.Int).Rand(rng, new(big.Int).Lsh(big.NewInt(1), uint(rng.Intn(257))))
		c := getCompact(v)
		got, neg, ovf := decodeCompact(c)
		if neg || ovf || got.Cmp(v) > 0 {
			t.Fatalf("%x: compact 0x%08x decodes to %x (negative %v, overflow %v)", v, c, got, neg, ovf)
		}
		dropped := uint(0)
		if size := c >> 24; size > 3 {
			dropped = uint(8 * (size - 3))
		}
		if new(big.Int).Sub(v, got).BitLen() > int(dropped) {
			t.Fatalf("%x: compact 0x%08x loses more than its low %d bits", v, c, dropped)
		}
		if again := getCompact(got); again != c {
			t.Fatalf("%x: compact 0x%08x re-encodes as 0x%08x", v, c, again)
		}
	}
}

// getBlockProof is GetBlockProof (src/block_index.cpp in the node) as the
// node computes it in 256-bit arithmetic: ~target / (target + 1) + 1, or 0
// for bits SetCompact flags or that decode to zero.
func getBlockProof(bits uint32) *big.Int {
	target, neg, ovf := decodeCompact(bits)
	if neg || ovf || target.Sign() == 0 {
		return new(big.Int)
	}
	q := new(big.Int).Sub(mask256, target) // ~target
	q.Quo(q, new(big.Int).Add(target, big.NewInt(1)))
	return q.Add(q, big.NewInt(1))
}

// TestWorkForHeaderIsGetBlockProof: the chain work the store sums, and the
// difficulty algorithm reads, equals the node's GetBlockProof for every kind
// of bits, flagged and out-of-range ones included.
func TestWorkForHeaderIsGetBlockProof(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	bits := []uint32{0, 0x1d00ffff, 0x18207256, 0x207fffff, 0x2000ffff, 0x03000001, 0x01000001,
		0x2100ffff, 0x2101ffff, 0x22000001, 0x23000001, 0xff123456, 0x1d80ffff, 0x01fedcba, 0x1d800000}
	for i := 0; i < 20000; i++ {
		bits = append(bits, rng.Uint32(), uint32(rng.Intn(0x24))<<24|uint32(rng.Intn(0x1000000)))
	}
	for _, b := range bits {
		if got, want := WorkForHeader(&wire.BlockHeader{Bits: b}), getBlockProof(b); got.Cmp(want) != 0 {
			t.Fatalf("bits 0x%08x: work %v, GetBlockProof %v", b, got, want)
		}
	}
}

// TestValidatePoWChecksTheTargetRange: ValidatePoW rejects bits 0x2100ffff,
// easier than the limit, even for a header whose hash meets that target (the
// old check accepted it), and still rejects a hash above a valid target.
func TestValidatePoWChecksTheTargetRange(t *testing.T) {
	hdr := wire.NewBlockHeader(0x20000000, &chainhash.Hash{}, &chainhash.Hash{1}, 0x2100ffff, 0)
	for hash := hdr.BlockHash(); hashToBig(hash[:]).Cmp(compactToBig(hdr.Bits)) > 0; hash = hdr.BlockHash() {
		hdr.Nonce++
	}
	if err := ValidatePoW(hdr); !errors.Is(err, ErrTargetOutOfRange) {
		t.Fatalf("err = %v, want ErrTargetOutOfRange", err)
	}
	hdr.Bits = 0x03000001 // target 1: no real hash meets it
	if err := ValidatePoW(hdr); err == nil || errors.Is(err, ErrTargetOutOfRange) || !strings.Contains(err.Error(), "exceeds target") {
		t.Fatalf("err = %v, want the hash-exceeds-target error", err)
	}
}

// TestProductionStoresUseMainnetRules: NewStore and NewTestStore both get the
// mainnet rules; NewTestStore differs only in skipping the hash comparison,
// so it still rejects a target easier than the mainnet limit. No code outside
// _test.go files assigns a store's rules or skipPoW field except NewStore and
// NewTestStore themselves.
func TestProductionStoresUseMainnetRules(t *testing.T) {
	if want := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 224), big.NewInt(1)); mainnetPowLimit.Cmp(want) != 0 {
		t.Fatalf("mainnet proof-of-work limit %x, want 2^224 - 1", mainnetPowLimit)
	}
	genesis := genesisHash(t)
	atLimit := wire.NewBlockHeader(1, &genesis, &chainhash.Hash{2}, 0x1d00ffff, 0) // no real proof of work
	easy := wire.NewBlockHeader(1, &genesis, &chainhash.Hash{2}, 0x207fffff, 0)
	for _, tc := range []struct {
		name string
		open func(string) (*Store, error)
		skip bool
	}{{"NewStore", NewStore, false}, {"NewTestStore", NewTestStore, true}} {
		s, err := tc.open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		r := s.rules
		if s.skipPoW != tc.skip || s.diff == nil || r.powLimit.Cmp(mainnetPowLimit) != 0 ||
			r.checkpoint.height != 976000 || r.checkpoint.hash.String() != mainnetCheckpointHash || r.daaHeight != 504031 {
			t.Errorf("%s: skipPoW %v, rules %+v", tc.name, s.skipPoW, r)
		}
		if err := s.AddHeaders(1, []*wire.BlockHeader{easy}); !errors.Is(err, ErrTargetOutOfRange) {
			t.Errorf("%s: bits 0x207fffff: err = %v, want ErrTargetOutOfRange", tc.name, err)
		}
		err = s.AddHeaders(1, []*wire.BlockHeader{atLimit})
		if tc.skip && err != nil {
			t.Errorf("%s: a header at the limit without proof of work: %v, want accepted", tc.name, err)
		}
		if !tc.skip && (err == nil || !strings.Contains(err.Error(), "exceeds target")) {
			t.Errorf("%s: a header at the limit without proof of work: err = %v, want the hash rejected", tc.name, err)
		}
		_ = s.Close()
	}
}

// TestDifficultyFloorBoundary: with 144 headers of work 400 before it (an
// average of 400), a header of work 100, exactly a quarter, passes and one of
// 99 fails. With 143 headers in the window, or below height 144, the floor
// does not apply.
func TestDifficultyFloorBoundary(t *testing.T) {
	full := newRuleWindow(5000, floorWindow)
	for i := 0; i < floorWindow; i++ {
		full.push(int64(i)*600, big.NewInt(400))
	}
	h := uint32(5000 + floorWindow)
	if err := full.checkFloor(h, big.NewInt(100)); err != nil {
		t.Fatalf("work 100: %v", err)
	}
	if err := full.checkFloor(h, big.NewInt(99)); !errors.Is(err, ErrDifficultyFloor) {
		t.Fatalf("work 99: err = %v, want ErrDifficultyFloor", err)
	}
	// An uneven sum: 143 x 400 + 401 = 57601, a quarter-average of 100.0017.
	uneven := newRuleWindow(5000, floorWindow)
	for i := 0; i < floorWindow; i++ {
		uneven.push(int64(i)*600, big.NewInt(int64(400+i/(floorWindow-1))))
	}
	if err := uneven.checkFloor(h, big.NewInt(100)); !errors.Is(err, ErrDifficultyFloor) {
		t.Fatalf("work 100 under a quarter-average of 100.0017: err = %v, want ErrDifficultyFloor", err)
	}
	if err := uneven.checkFloor(h, big.NewInt(101)); err != nil {
		t.Fatalf("work 101: %v", err)
	}

	short := newRuleWindow(5001, floorWindow)
	for i := 0; i < floorWindow-1; i++ {
		short.push(int64(i)*600, big.NewInt(400))
	}
	if err := short.checkFloor(h, big.NewInt(0)); err != nil {
		t.Fatalf("143 headers in the window: %v", err)
	}
	low := newRuleWindow(0, floorWindow)
	for i := 0; i < floorWindow-1; i++ {
		low.push(int64(i)*600, big.NewInt(400))
	}
	if err := low.checkFloor(floorWindow-1, big.NewInt(0)); err != nil {
		t.Fatalf("height 143: %v", err)
	}
}

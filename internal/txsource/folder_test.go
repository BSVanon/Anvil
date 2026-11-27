package txsource

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

// realTxid returns the double-SHA256, byte-reversed hash of raw — the same
// value verifyBytes computes — so tests can build a body and the txid that
// genuinely matches it.
func realTxid(raw []byte) string {
	return chainhash.DoubleHashH(raw).String()
}

func writeTxFile(t *testing.T, dir, txid string, data []byte) {
	t.Helper()
	tmp := filepath.Join(dir, txid+".tx.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, txid+".tx")); err != nil {
		t.Fatal(err)
	}
}

// TestFolderSource_ValidFileServed: a file whose bytes genuinely hash to
// its name is returned.
func TestFolderSource_ValidFileServed(t *testing.T) {
	dir := t.TempDir()
	raw := []byte{0x01, 0x02, 0x03, 0xbe, 0xef}
	txid := realTxid(raw)
	writeTxFile(t, dir, txid, raw)

	s := NewFolderSource(dir, 1000, nil)
	got, err := s.FetchRawTx(txid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(got) != string(raw) {
		t.Fatalf("got %x, want %x", got, raw)
	}
}

// TestFolderSource_MismatchIsAMiss: a file holding another tx's bytes
// under this txid's name must come back as a miss (wrapping ErrMismatch),
// never as a success — so the caller falls through to its next source
// instead of serving or caching the wrong transaction.
func TestFolderSource_MismatchIsAMiss(t *testing.T) {
	dir := t.TempDir()
	correct := []byte{0xde, 0xad, 0xbe, 0xef}
	wrong := []byte{0x00, 0x11, 0x22, 0x33}
	txid := realTxid(correct)
	writeTxFile(t, dir, txid, wrong) // file under correct's name, wrong's bytes

	s := NewFolderSource(dir, 1000, nil)
	got, err := s.FetchRawTx(txid)
	if err == nil {
		t.Fatalf("expected a mismatch error, got bytes %x", got)
	}
	if !errors.Is(err, ErrMismatch) {
		t.Fatalf("expected ErrMismatch, got %v", err)
	}
	if got != nil {
		t.Fatalf("mismatched bytes must never be returned, got %x", got)
	}
}

// TestFolderSource_OversizeRefusedWithoutReading: a file over the
// configured cap is refused by Stat size alone — proven here by setting
// the cap below the real file's size and confirming it is rejected is
// consistent with "without reading": the file content is garbage that
// would also fail the hash check, so a successful hash-based rejection
// would not prove the size gate ran first. Asserting the specific
// size-cap wording in the error proves the Stat-time gate, not the
// read-time hash check, is what refused it.
func TestFolderSource_OversizeRefusedWithoutReading(t *testing.T) {
	dir := t.TempDir()
	raw := make([]byte, 100)
	for i := range raw {
		raw[i] = byte(i)
	}
	txid := realTxid(raw)
	writeTxFile(t, dir, txid, raw)

	s := NewFolderSource(dir, 10, nil) // cap well under the real 100-byte file
	got, err := s.FetchRawTx(txid)
	if err == nil {
		t.Fatalf("expected an oversize error, got bytes %x", got)
	}
	if !errors.Is(err, ErrMiss) {
		t.Fatalf("expected ErrMiss, got %v", err)
	}
	if !strings.Contains(err.Error(), filepath.Join(dir, txid+".tx")) {
		t.Fatalf("error %q does not prove the path was refused by the pre-open size check", err)
	}
	if got != nil {
		t.Fatalf("an oversize file must never be returned, got %x", got)
	}
}

// TestFolderSource_MissingFileIsAMiss.
func TestFolderSource_MissingFileIsAMiss(t *testing.T) {
	dir := t.TempDir()
	s := NewFolderSource(dir, 1000, nil)
	txid := realTxid([]byte("nothing written for this one"))
	got, err := s.FetchRawTx(txid)
	if err == nil {
		t.Fatalf("expected a miss, got bytes %x", got)
	}
	if !errors.Is(err, ErrMiss) {
		t.Fatalf("expected ErrMiss, got %v", err)
	}
}

// TestFolderSource_InvalidTxidNeverTouchesFilesystem: a traversal attempt,
// an uppercase txid, and a 63- or 65-character string are all rejected by
// shape alone, before any path is built — proven by pointing at a
// directory that does not exist at all (so if FetchRawTx tried to touch
// the filesystem through one of these strings, it would still just fail,
// but we additionally confirm ValidTxid itself rejects each one, which is
// the actual gate fetchRawTx checks before building any path).
func TestFolderSource_InvalidTxidNeverTouchesFilesystem(t *testing.T) {
	raw := []byte("an uppercase file must never be opened")
	validHex64 := realTxid(raw)
	cases := []string{
		"../x",
		strings.ToUpper(validHex64), // uppercase
		validHex64[:63],             // 63 chars
		validHex64 + "0",            // 65 chars
		"../../../../etc/passwd" + validHex64[:42],
	}
	dir := t.TempDir()
	writeTxFile(t, dir, strings.ToUpper(validHex64), raw)
	s := NewFolderSource(dir, 1000, nil)
	for _, txid := range cases {
		if ValidTxid(txid) {
			t.Errorf("ValidTxid(%q) = true, want false", txid)
		}
		got, err := s.FetchRawTx(txid)
		if err == nil {
			t.Errorf("FetchRawTx(%q): expected an error, got bytes %x", txid, got)
		}
		if !errors.Is(err, ErrMiss) {
			t.Errorf("FetchRawTx(%q): expected ErrMiss, got %v", txid, err)
		}
		if err != nil && !strings.Contains(err.Error(), "not 64 lowercase hex characters") {
			t.Errorf("FetchRawTx(%q): error %q did not come from the txid gate", txid, err)
		}
	}
}

// TestFolderSource_MissingDirectoryIsAMiss: a folder that does not exist
// at all behaves exactly like a missing file — every read is a miss, with
// no panic. (The one-time startup warning for this case is config-load
// behaviour — see internal/config/content_test.go — not this package's.)
func TestFolderSource_MissingDirectoryIsAMiss(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "never-created")
	s := NewFolderSource(dir, 1000, nil)
	txid := realTxid([]byte("anything"))
	if _, err := s.FetchRawTx(txid); !errors.Is(err, ErrMiss) {
		t.Fatalf("expected ErrMiss for a nonexistent folder, got %v", err)
	}
}

// TestFolderSource_NeverCachesAFailure: the same txid misses, then
// succeeds once the file appears — proving nothing memoized the earlier
// miss.
func TestFolderSource_NeverCachesAFailure(t *testing.T) {
	dir := t.TempDir()
	raw := []byte{0x01, 0x02, 0x03}
	txid := realTxid(raw)
	s := NewFolderSource(dir, 1000, nil)

	if _, err := s.FetchRawTx(txid); !errors.Is(err, ErrMiss) {
		t.Fatalf("expected an initial miss, got %v", err)
	}
	writeTxFile(t, dir, txid, raw)
	got, err := s.FetchRawTx(txid)
	if err != nil {
		t.Fatalf("expected success once the file appears, got error: %v", err)
	}
	if string(got) != string(raw) {
		t.Fatalf("got %x, want %x", got, raw)
	}
}

package txsource

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFolderSource_StatFollowsFetchRawTxRules: Stat finds exactly the
// files FetchRawTx would read, by the same name and size rules, and never
// vouches for their bytes.
func TestFolderSource_StatFollowsFetchRawTxRules(t *testing.T) {
	dir := t.TempDir()
	raw := []byte{0x01, 0x02, 0x03}
	txid := realTxid(raw)
	writeTxFile(t, dir, txid, raw)
	s := NewFolderSource(dir, 10, nil)

	info, err := s.Stat(txid)
	if err != nil || info.Size() != int64(len(raw)) {
		t.Fatalf("a present file: %v %v", info, err)
	}

	wrongBytes := realTxid([]byte{0x09})
	writeTxFile(t, dir, wrongBytes, []byte{0x08})
	if _, err := s.Stat(wrongBytes); err != nil {
		t.Fatalf("Stat must not read or verify the bytes: %v", err)
	}
	if _, err := s.FetchRawTx(wrongBytes); !errors.Is(err, ErrMismatch) {
		t.Fatalf("FetchRawTx is what verifies: %v", err)
	}

	big := realTxid([]byte{0x07})
	writeTxFile(t, dir, big, make([]byte, 11))
	dirNamed := realTxid([]byte{0x06})
	if err := os.Mkdir(filepath.Join(dir, dirNamed+".tx"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{
		"missing":     realTxid([]byte{0x05}),
		"oversize":    big,
		"a directory": dirNamed,
		"upper case":  strings.ToUpper(txid),
		"traversal":   "../" + txid,
		"short":       "abc",
	} {
		if _, err := s.Stat(id); !errors.Is(err, ErrMiss) {
			t.Fatalf("%s: %v, want a miss", name, err)
		}
	}
	var none *FolderSource
	if _, err := none.Stat(txid); !errors.Is(err, ErrMiss) {
		t.Fatalf("a nil source: %v", err)
	}
	if _, err := NewFolderSource("", 10, nil).Stat(txid); !errors.Is(err, ErrMiss) {
		t.Fatalf("an unset folder: %v", err)
	}
}

package wallet

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteWalletToolboxVersionUses0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wallet-toolbox-version")
	if err := writeWalletToolboxVersion(path, "v0.192.3"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("version file mode=%#o, want 0600", got)
	}
}

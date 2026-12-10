package migrationrun

import (
	"os"
	"testing"
)

func TestWriteMarkerUses0600(t *testing.T) {
	dir := t.TempDir()
	if err := writeMarker(dir, markerState{}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(MarkerPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("marker file mode=%#o, want 0600", got)
	}
}

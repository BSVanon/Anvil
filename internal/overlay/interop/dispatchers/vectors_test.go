package dispatchers

import (
	"errors"
	"io/fs"
	"os"
	"testing"
)

// skipIfNoVectors skips when the vector directory is absent from a checkout;
// a directory that exists but is malformed still fails in LoadAll.
func skipIfNoVectors(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		t.Skip("docs/internal/conformance-vectors is not tracked and is absent in this checkout")
	}
}

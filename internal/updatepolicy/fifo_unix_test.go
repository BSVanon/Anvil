//go:build linux || darwin

package updatepolicy

import (
	"testing"

	"golang.org/x/sys/unix"
)

func makeTestFIFO(t *testing.T, path string) {
	t.Helper()
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
}

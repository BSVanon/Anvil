//go:build !linux && !darwin

package updatepolicy

import "testing"

func makeTestFIFO(t *testing.T, _ string) {
	t.Helper()
	t.Skip("FIFO metadata test is unsupported on this system")
}

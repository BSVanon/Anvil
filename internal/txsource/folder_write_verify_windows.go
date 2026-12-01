//go:build windows

package txsource

import "errors"

func (w *FolderWriter) existingTargetVerified(string, string) (bool, error) {
	return false, errors.New("transaction folder writes are unsupported on this system")
}

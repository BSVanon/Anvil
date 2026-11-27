//go:build !linux && !darwin && !freebsd

package main

import (
	"errors"
	"os"
)

// Non-Unix builds do not run systemd, but retain a compiling, process-local
// best-effort lock for CLI tooling and cross-build verification.
func acquireUpgradeLock(path string) (func(), bool, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
	if errors.Is(err, os.ErrExist) {
		return func() {}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return func() {
		_ = file.Close()
		_ = os.Remove(path)
	}, true, nil
}

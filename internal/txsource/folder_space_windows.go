//go:build windows

package txsource

import "errors"

func availableBytes(string) (uint64, error) {
	return 0, errors.New("transaction folder writes are unsupported on this system")
}

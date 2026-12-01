//go:build !linux && !darwin

package main

func readTrustedUnit(string, int) ([]byte, bool) {
	return nil, false
}

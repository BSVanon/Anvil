//go:build !linux && !darwin && !freebsd

package main

import (
	"errors"
	"os"
)

type binaryIdentity struct {
	missing bool
	size    int64
	modNano int64
}

func installedBinaryIdentity(path string) (binaryIdentity, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return binaryIdentity{missing: true}, nil
	}
	if err != nil {
		return binaryIdentity{}, err
	}
	return binaryIdentity{size: info.Size(), modNano: info.ModTime().UnixNano()}, nil
}

func (identity binaryIdentity) equal(other binaryIdentity) bool { return identity == other }

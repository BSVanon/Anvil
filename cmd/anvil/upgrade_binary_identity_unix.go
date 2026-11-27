//go:build linux || darwin || freebsd

package main

import (
	"errors"
	"os"
	"syscall"
)

type binaryIdentity struct {
	missing bool
	device  uint64
	inode   uint64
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
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return binaryIdentity{}, errors.New("installed binary has no device/inode identity")
	}
	return binaryIdentity{device: uint64(stat.Dev), inode: uint64(stat.Ino), size: info.Size(), modNano: info.ModTime().UnixNano()}, nil
}

func (identity binaryIdentity) equal(other binaryIdentity) bool { return identity == other }

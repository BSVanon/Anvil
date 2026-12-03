//go:build !linux && !darwin

package main

import (
	"io"
	"os"
	"path/filepath"
)

func atomicReplaceReader(destination string, source io.Reader, perm os.FileMode, owner func(string) error) error {
	commit, cleanup, err := prepareAtomicReplaceReader(destination, source, perm, owner)
	if err != nil {
		return err
	}
	defer cleanup()
	return commit()
}

func prepareAtomicReplaceReader(destination string, source io.Reader, perm os.FileMode, owner func(string) error) (func() error, func(), error) {
	tmp, err := os.CreateTemp(filepath.Dir(destination), ".anvil-stage-*")
	if err != nil {
		return nil, nil, err
	}
	path := tmp.Name()
	cleanup := func() { _ = os.Remove(path) }
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		cleanup()
		return nil, nil, err
	}
	if owner != nil {
		if err := owner(path); err != nil {
			tmp.Close()
			cleanup()
			return nil, nil, err
		}
	}
	if _, err := io.Copy(tmp, source); err != nil {
		tmp.Close()
		cleanup()
		return nil, nil, err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return nil, nil, err
	}
	return func() error { return os.Rename(path, destination) }, cleanup, nil
}

func atomicReplaceBytes(destination string, raw []byte, perm os.FileMode, owner func(string) error) error {
	return atomicReplaceReader(destination, bytesReader(raw), perm, owner)
}

func bytesReader(raw []byte) io.Reader { return &byteSliceReader{raw: raw} }

type byteSliceReader struct{ raw []byte }

func (reader *byteSliceReader) Read(p []byte) (int, error) {
	if len(reader.raw) == 0 {
		return 0, io.EOF
	}
	n := copy(p, reader.raw)
	reader.raw = reader.raw[n:]
	return n, nil
}

func atomicReplaceSymlink(path, target string) error {
	tmp := path + ".temporary-link"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	defer os.Remove(tmp)
	return os.Rename(tmp, path)
}

//go:build linux || darwin

package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func atomicReplaceReader(destination string, source io.Reader, perm os.FileMode, owner func(string) error) (err error) {
	commit, cleanup, err := prepareAtomicReplaceReader(destination, source, perm, owner)
	if err != nil {
		return err
	}
	defer cleanup()
	return commit()
}

func prepareAtomicReplaceReader(destination string, source io.Reader, perm os.FileMode, owner func(string) error) (commit func() error, cleanup func(), err error) {
	dirPath, name := filepath.Dir(destination), filepath.Base(destination)
	dirFD, err := unix.Open(dirPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open staging directory: %w", err)
	}
	tmpName, fd, err := createStagingFile(dirFD)
	if err != nil {
		_ = unix.Close(dirFD)
		return nil, nil, err
	}
	tmpPath := filepath.Join(dirPath, tmpName)
	committed := false
	ready := false
	cleanup = func() {
		if fd >= 0 {
			_ = unix.Close(fd)
			fd = -1
		}
		if dirFD >= 0 {
			if !committed {
				_ = unix.Unlinkat(dirFD, tmpName, 0)
			}
			_ = unix.Close(dirFD)
			dirFD = -1
		}
	}
	defer func() {
		if !ready {
			cleanup()
		}
	}()
	if err := unix.Fchmod(fd, uint32(perm.Perm())); err != nil {
		return nil, nil, err
	}
	if owner != nil {
		// Production's owner callback means root:root. Apply that identity to
		// the open inode so an exchanged pathname can never be followed.
		if err := unix.Fchown(fd, 0, 0); err != nil {
			return nil, nil, err
		}
	}
	file := os.NewFile(uintptr(fd), tmpPath)
	if _, err := io.Copy(file, source); err != nil {
		return nil, nil, fmt.Errorf("write staging file: %w", err)
	}
	if err := file.Sync(); err != nil {
		return nil, nil, fmt.Errorf("sync staging file: %w", err)
	}
	var written unix.Stat_t
	if err := unix.Fstat(fd, &written); err != nil || written.Mode&unix.S_IFMT != unix.S_IFREG || written.Nlink != 1 {
		return nil, nil, errorsStagingChanged()
	}
	if err := file.Close(); err != nil {
		return nil, nil, fmt.Errorf("close staging file: %w", err)
	}
	fd = -1
	commit = func() error {
		if committed || dirFD < 0 {
			return errorsStagingChanged()
		}
		if err := unix.Renameat(dirFD, tmpName, dirFD, name); err != nil {
			return fmt.Errorf("rename staging file: %w", err)
		}
		committed = true
		if err := unix.Fsync(dirFD); err != nil {
			return fmt.Errorf("sync staging directory: %w", err)
		}
		var installed unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &installed, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
			installed.Mode&unix.S_IFMT != unix.S_IFREG || installed.Nlink != 1 || installed.Dev != written.Dev || installed.Ino != written.Ino {
			return errorsStagingChanged()
		}
		return nil
	}
	ready = true
	return commit, cleanup, nil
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

func createStagingFile(dirFD int) (string, int, error) {
	for attempts := 0; attempts < 32; attempts++ {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", -1, err
		}
		name := ".anvil-stage-" + hex.EncodeToString(random[:])
		fd, err := unix.Openat(dirFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if err == nil {
			return name, fd, nil
		}
		if err != unix.EEXIST {
			return "", -1, err
		}
	}
	return "", -1, errorsStagingChanged()
}

func atomicReplaceSymlink(path, target string) error {
	dirPath, name := filepath.Dir(path), filepath.Base(path)
	dirFD, err := unix.Open(dirPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	tmp := ".anvil-link-" + hex.EncodeToString(random[:])
	if err := unix.Symlinkat(target, dirFD, tmp); err != nil {
		return err
	}
	defer unix.Unlinkat(dirFD, tmp, 0)
	var written unix.Stat_t
	if err := unix.Fstatat(dirFD, tmp, &written, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if err := unix.Renameat(dirFD, tmp, dirFD, name); err != nil {
		return err
	}
	var installed unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &installed, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
		installed.Mode&unix.S_IFMT != unix.S_IFLNK || installed.Dev != written.Dev || installed.Ino != written.Ino {
		return errorsStagingChanged()
	}
	return unix.Fsync(dirFD)
}

func errorsStagingChanged() error { return fmt.Errorf("staging entry changed before commit") }

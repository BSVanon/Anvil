package sidecar

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BSVanon/Anvil/internal/sitesfile"
	"golang.org/x/sys/unix"
)

var (
	errSidecarFile  = errors.New("invalid sidecar file")
	errLockRequired = errors.New("sidecar reconciliation requires a registry lock")
)

type fileStamp struct {
	modified time.Time
	size     int64
	mode     os.FileMode
	inode    uint64
	device   uint64
	digest   [sha256.Size]byte
	failed   bool
}

// withSidecarLock takes the same advisory lock for watchers and writers.
// Passive readers may inspect an atomic snapshot without creating a lock.
func withSidecarLock(ctx context.Context, path string, create bool, fn func(locked bool) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	flags := os.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path+".lock", flags, 0640)
	if !create && errors.Is(err, os.ErrNotExist) {
		return fn(false)
	}
	if err != nil {
		return errSidecarFile
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return errSidecarFile
	}

	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return errSidecarFile
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(true)
}

func readJSON(path string, v any, secret bool) (fileStamp, error) {
	return readSidecarJSON(path, v, true, secret)
}

func readSidecarJSON(path string, v any, private, secret bool) (fileStamp, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return fileStamp{}, nil
	}
	if err != nil {
		return fileStamp{failed: true}, errSidecarFile
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fileStamp{failed: true}, errSidecarFile
	}
	stat := info.Sys().(*syscall.Stat_t)
	stamp := fileStamp{
		modified: info.ModTime(), size: info.Size(), mode: info.Mode(),
		inode: uint64(stat.Ino), device: uint64(stat.Dev),
	}
	if !info.Mode().IsRegular() || (private && info.Mode() != 0600) || info.Size() > maxSidecarFileBytes ||
		(secret && stat.Uid != uint32(os.Getuid())) {
		return stamp, errSidecarFile
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSidecarFileBytes+1))
	if err != nil || len(data) > maxSidecarFileBytes {
		stamp.failed = true
		return stamp, errSidecarFile
	}
	stamp.digest = sha256.Sum256(data)
	if !utf8.Valid(data) || json.Unmarshal(data, v) != nil {
		return stamp, errSidecarFile
	}
	return stamp, nil
}

func writeJSON(path string, v any) error {
	data, err := encodeSidecarJSON(v)
	if err != nil {
		return err
	}
	return writeSidecarJSON(path, data)
}

func encodeSidecarJSON(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(data)+1 > maxSidecarFileBytes {
		return nil, &entryRefusal{"sidecar file exceeds 64 KiB"}
	}
	return append(data, '\n'), nil
}

func writeSidecarJSON(path string, data []byte) error {
	return sitesfile.AtomicWriteFile(path, data, 0600, -1, -1)
}

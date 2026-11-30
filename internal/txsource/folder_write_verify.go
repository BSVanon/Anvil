package txsource

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"golang.org/x/sys/unix"
)

var (
	errFolderWriteTooLarge = errors.New("txsource: folder transaction exceeds its size limit")
	errFolderWriteInvalid  = errors.New("txsource: bytes are not exactly one standard transaction")
)

// verifyFolderWriteBytes is the writer's single byte-validation boundary for
// both incoming bytes and an existing target opened through a no-follow fd.
func verifyFolderWriteBytes(raw []byte, txid string, maxBytes int64) error {
	if int64(len(raw)) > maxBytes {
		return errFolderWriteTooLarge
	}
	if err := verifyBytes(raw, txid); err != nil {
		return err
	}
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		return fmt.Errorf("%w: %v", errFolderWriteInvalid, err)
	}
	if !bytes.Equal(tx.Bytes(), raw) {
		return errFolderWriteInvalid
	}
	return nil
}

func (w *FolderWriter) existingTargetVerified(path, txid string) (bool, error) {
	if w.beforeExistingOpen != nil {
		if err := w.beforeExistingOpen(); err != nil {
			return false, err
		}
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open existing folder transaction without following links: %w", err)
	}
	f := os.NewFile(uintptr(fd), path)
	if f == nil {
		_ = unix.Close(fd)
		return false, errors.New("open existing folder transaction: invalid file descriptor")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("stat open folder transaction: %w", err)
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("txsource: open transaction path is not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, w.maxBytes+1))
	if err != nil {
		return false, fmt.Errorf("read existing folder transaction: %w", err)
	}
	return verifyFolderWriteBytes(raw, txid, w.maxBytes) == nil, nil
}

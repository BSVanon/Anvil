package txsource

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/BSVanon/Anvil/internal/fsutil"
)

// BatchMaxItems and BatchMaxBytes bound every folder write batch.
const (
	BatchMaxItems = 1000
	BatchMaxBytes = 64 << 20
)

// ResultStatus is the outcome for one requested transaction.
type ResultStatus string

const (
	StatusWritten  ResultStatus = "written"
	StatusExists   ResultStatus = "exists"
	StatusRepaired ResultStatus = "repaired"
	StatusInvalid  ResultStatus = "invalid"
	StatusMismatch ResultStatus = "mismatch"
	StatusTooLarge ResultStatus = "too_large"
	StatusNoSpace  ResultStatus = "no_space"
)

var (
	ErrBatchTooLarge        = errors.New("txsource: folder batch exceeds its limit")
	ErrBatchStopped         = errors.New("txsource: folder batch stopped")
	ErrInvalidTxID          = errors.New("txsource: invalid txid")
	ErrFolderOutsideDataDir = errors.New("tx_folder not writable by the node")
)

// PutItem is one raw transaction to store under TxID.
type PutItem struct {
	TxID string
	Raw  []byte
}

// PutResult is the result for one PutItem.
type PutResult struct {
	TxID   string       `json:"txid"`
	Status ResultStatus `json:"status"`
}

// CheckResult describes a named transaction file. Verified proves the current
// bytes hash to TxID, using the same reader that serves content.
type CheckResult struct {
	Exists   bool  `json:"exists"`
	Size     int64 `json:"size"`
	Verified bool  `json:"verified"`
}

// FolderEntry is a checked transaction file returned by List.
type FolderEntry struct {
	TxID string `json:"txid"`
	CheckResult
}

// FolderWriter writes files that FolderSource reads. Its function fields keep
// filesystem boundaries testable without changing production behavior.
type FolderWriter struct {
	dir                string
	maxBytes           int64
	minFree            uint64
	source             *FolderSource
	freeBytes          func(string) (uint64, error)
	syncDir            func(string) error
	afterTempWrite     func() error
	beforeExistingOpen func() error
}

// FolderWriterOption replaces a writer filesystem boundary when embedding the
// writer in a host with its own filesystem implementation.
type FolderWriterOption func(*FolderWriter)

// WithDirectorySync replaces the directory synchronization operation.
func WithDirectorySync(syncDir func(string) error) FolderWriterOption {
	return func(w *FolderWriter) {
		if syncDir != nil {
			w.syncDir = syncDir
		}
	}
}

// NewFolderWriter builds a writer that uses the folder reader's filename,
// size, and byte-verification rules. minFree is the required available space.
func NewFolderWriter(dir string, maxBytes int64, minFree uint64, options ...FolderWriterOption) *FolderWriter {
	w := &FolderWriter{
		dir:       dir,
		maxBytes:  maxBytes,
		minFree:   minFree,
		source:    NewFolderSource(dir, maxBytes, nil),
		freeBytes: availableBytes,
		syncDir:   fsutil.SyncDir,
	}
	for _, option := range options {
		option(w)
	}
	return w
}

// Put stores one verified transaction and synchronizes the directory once if
// it changes. It has the same result as a one-item PutBatch.
func (w *FolderWriter) Put(txid string, raw []byte) (PutResult, error) {
	results, err := w.PutBatch([]PutItem{{TxID: txid, Raw: raw}}, nil)
	if len(results) == 0 {
		return PutResult{TxID: txid}, err
	}
	return results[0], err
}

// Check reports whether txid exists, its size, and whether its current bytes
// verify. An invalid txid is rejected before any path is built.
func (w *FolderWriter) Check(txid string) (CheckResult, error) {
	if w == nil || w.dir == "" {
		return CheckResult{}, errors.New("txsource: folder writer is not configured")
	}
	if !ValidTxid(txid) {
		return CheckResult{}, ErrInvalidTxID
	}
	info, err := os.Stat(folderPath(w.dir, txid))
	if errors.Is(err, fs.ErrNotExist) {
		return CheckResult{}, nil
	}
	if err != nil {
		return CheckResult{}, fmt.Errorf("stat folder transaction: %w", err)
	}
	result := CheckResult{Exists: true, Size: info.Size()}
	_, err = w.source.FetchRawTx(txid)
	result.Verified = err == nil
	return result, nil
}

// List returns reader-shaped transaction filenames after (exclusive), sorted
// by txid. limit zero means the largest allowed page.
func (w *FolderWriter) List(after string, limit int) ([]FolderEntry, error) {
	if w == nil || w.dir == "" {
		return nil, errors.New("txsource: folder writer is not configured")
	}
	if after != "" && !ValidTxid(after) {
		return nil, ErrInvalidTxID
	}
	if limit < 0 || limit > BatchMaxItems {
		return nil, fmt.Errorf("txsource: list limit must be between 0 and %d", BatchMaxItems)
	}
	if limit == 0 {
		limit = BatchMaxItems
	}
	dirs, err := os.ReadDir(w.dir)
	if err != nil {
		return nil, fmt.Errorf("read folder: %w", err)
	}
	entries := make([]FolderEntry, 0, limit)
	for _, entry := range dirs { // os.ReadDir sorts by filename.
		name := entry.Name()
		if len(name) != 67 || filepath.Ext(name) != ".tx" {
			continue
		}
		txid := name[:64]
		if !ValidTxid(txid) || txid <= after {
			continue
		}
		checked, err := w.Check(txid)
		if err != nil || !checked.Exists {
			continue
		}
		entries = append(entries, FolderEntry{TxID: txid, CheckResult: checked})
		if len(entries) == limit {
			break
		}
	}
	return entries, nil
}

// CheckFolderWithinDataDir proves a folder is inside dataDir. Its deliberately
// path-free error is safe to return from an administrative boundary.
func CheckFolderWithinDataDir(folder, dataDir string) error {
	folderAbs, err := filepath.Abs(folder)
	if err != nil {
		return ErrFolderOutsideDataDir
	}
	dataAbs, err := filepath.Abs(dataDir)
	if err != nil {
		return ErrFolderOutsideDataDir
	}
	dataReal, err := filepath.EvalSymlinks(dataAbs)
	if err != nil {
		return ErrFolderOutsideDataDir
	}
	folderReal, err := resolveFolderPath(folderAbs)
	if err != nil {
		return ErrFolderOutsideDataDir
	}
	rel, err := filepath.Rel(filepath.Clean(dataReal), filepath.Clean(folderReal))
	if err != nil || rel == ".." || len(rel) >= 3 && rel[:3] == ".."+string(filepath.Separator) {
		return ErrFolderOutsideDataDir
	}
	return nil
}

// EnsureFolder creates an enabled folder only after the data-dir boundary
// check. The daemon uses this at startup; callers may use it before writing.
func EnsureFolder(folder, dataDir string) error {
	if err := CheckFolderWithinDataDir(folder, dataDir); err != nil {
		return err
	}
	if err := os.MkdirAll(folder, 0o750); err != nil {
		return fmt.Errorf("create transaction folder: %w", err)
	}
	if err := CheckFolderWithinDataDir(folder, dataDir); err != nil {
		return err
	}
	info, err := os.Stat(folder)
	if err != nil || !info.IsDir() {
		return errors.New("txsource: transaction folder is not a directory")
	}
	return nil
}

// resolveFolderPath evaluates every existing part of path and retains the
// missing suffix. This catches an existing symlink that would otherwise let a
// lexical descendant of dataDir escape before EnsureFolder creates it.
func resolveFolderPath(path string) (string, error) {
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(append([]string{resolved}, suffix...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", err
		}
		suffix = append([]string{filepath.Base(path)}, suffix...)
		path = parent
	}
}

func availableBytes(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

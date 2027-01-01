package txsource

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// oversizeLogInterval rate-limits the oversize warning to once per txid: a
// folder holding one permanently-oversize file must not be able to flood
// the log every time something asks for it.
const oversizeLogInterval = time.Minute

var openFile = os.OpenFile

// FolderSource reads raw transactions the operator's own app has already
// written to a local directory, one file per transaction, named
// "<txid>.tx" and holding the transaction's raw (binary, not hex) bytes.
// It is the first source both internal/content and internal/spv try for a
// raw transaction — a permanent local copy that survives any outside
// provider going away. See docs/operator/content-sources.md for the file
// format and the writer's atomic-rename contract.
//
// FetchRawTx never trusts a name it builds into a path: it validates the
// requested txid's shape before touching any path (so no other string
// ever reaches the filesystem), bounds how much it will read, and
// verifies the bytes it reads hash to the requested txid before returning
// them. A file that is missing, too large, or whose bytes don't match
// comes back as a miss, exactly like any other source failing — the
// caller moves on. Nothing here caches a failure: the operator's app may
// finish writing the file a moment later, and the very next call re-reads
// from disk.
type FolderSource struct {
	dir      string
	maxBytes int64
	logger   *slog.Logger
	oversize *onceLimiter
}

// NewFolderSource builds a reader over dir, refusing to read any file
// larger than maxBytes. maxBytes must be > 0 — internal/config validates
// this (and defaults it) at config load. logger may be nil.
func NewFolderSource(dir string, maxBytes int64, logger *slog.Logger) *FolderSource {
	if logger == nil {
		logger = slog.Default()
	}
	return &FolderSource{
		dir:      dir,
		maxBytes: maxBytes,
		logger:   logger,
		oversize: newOnceLimiter(oversizeLogInterval),
	}
}

// FetchRawTx returns txid's raw transaction bytes, or an error wrapping
// ErrMiss (ErrMismatch specifically, when the file's bytes don't hash to
// txid) if this folder has nothing usable for it right now. A nil
// receiver is a convenience for callers that hold a possibly-unconfigured
// *FolderSource (content.TxFolder is unset) and simply guard with
// `if s.txFolder != nil` already — calling through a nil pointer the same
// way every other optional source in this codebase is checked would be an
// easy mistake, so this makes it harmless instead.
func (s *FolderSource) FetchRawTx(txid string) ([]byte, error) {
	return s.fetchRawTx(context.Background(), txid, -1)
}

// FetchRawTxBounded applies an additional caller limit before opening or
// reading a local transaction. ErrResponseTooLarge reports that limit.
func (s *FolderSource) FetchRawTxBounded(ctx context.Context, txid string, maxRawBytes int64) ([]byte, error) {
	return s.fetchRawTx(ctx, txid, maxRawBytes)
}

func (s *FolderSource) fetchRawTx(ctx context.Context, txid string, maxRawBytes int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || s.dir == "" {
		return nil, ErrMiss
	}
	if !ValidTxid(txid) {
		return nil, fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	path := s.path(txid)
	maxBytes := s.maxBytes
	if maxRawBytes >= 0 {
		maxBytes = min(maxBytes, maxRawBytes)
	}

	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMiss, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: path is not a regular file", ErrMiss)
	}
	if maxRawBytes >= 0 && info.Size() > maxRawBytes {
		return nil, ErrResponseTooLarge
	}
	if info.Size() > maxBytes {
		s.logOversize(txid, info.Size())
		return nil, fmt.Errorf("%w: %s is %d bytes, over the %d-byte cap", ErrMiss, path, info.Size(), s.maxBytes)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // #nosec G304 -- path is dir + a validated 64-lowercase-hex txid + ".tx"; no other input reaches it
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMiss, err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: stat open file: %v", ErrMiss, err)
	}
	if !opened.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: open path is not a regular file", ErrMiss)
	}
	if maxRawBytes >= 0 && opened.Size() > maxRawBytes {
		return nil, ErrResponseTooLarge
	}
	if opened.Size() > maxBytes {
		s.logOversize(txid, opened.Size())
		return nil, fmt.Errorf("%w: open file is %d bytes, over the %d-byte cap", ErrMiss, opened.Size(), s.maxBytes)
	}

	var reader io.Reader = f
	if maxRawBytes >= 0 {
		reader = folderContextReader{ctx: ctx, reader: f}
	}
	raw, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMiss, err)
	}
	if maxRawBytes >= 0 && int64(len(raw)) > maxRawBytes {
		return nil, ErrResponseTooLarge
	}
	if int64(len(raw)) > maxBytes {
		// Grew between Stat and Read (the app is still writing, or the
		// rename landed a bigger file after the Stat above). Same refusal,
		// same once-per-txid warning, as the Stat-time check.
		s.logOversize(txid, int64(len(raw)))
		return nil, fmt.Errorf("%w: exceeds %d bytes", ErrMiss, s.maxBytes)
	}

	if verr := verifyBytes(raw, txid); verr != nil {
		return nil, verr
	}
	return raw, nil
}

type folderContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r folderContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// path is txid's file. Callers validate txid with ValidTxid first, so no
// other string ever reaches the filesystem.
func (s *FolderSource) path(txid string) string { return folderPath(s.dir, txid) }

// folderPath is the only filename rule shared by the folder reader and
// writer. Callers validate txid with ValidTxid before using it.
func folderPath(dir, txid string) string { return filepath.Join(dir, txid+".tx") }

// Stat describes txid's file under FetchRawTx's name rule and size cap,
// without opening or reading it, and refuses anything but a regular file.
// An invalid txid, or a missing, oversize or non-regular file, is an error
// wrapping ErrMiss. Stat never checks the bytes: only FetchRawTx proves a
// file holds the transaction it is named for.
func (s *FolderSource) Stat(txid string) (os.FileInfo, error) {
	if s == nil || s.dir == "" {
		return nil, ErrMiss
	}
	if !ValidTxid(txid) {
		return nil, fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	info, err := os.Stat(s.path(txid))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMiss, err)
	}
	if !info.Mode().IsRegular() || info.Size() > s.maxBytes {
		return nil, fmt.Errorf("%w: not a regular file within the %d-byte cap", ErrMiss, s.maxBytes)
	}
	return info, nil
}

func (s *FolderSource) logOversize(txid string, size int64) {
	if s.oversize.allow(txid) {
		s.logger.Warn("txsource: local tx file exceeds the configured size cap, refusing to read it",
			"size", size, "max", s.maxBytes)
	}
}

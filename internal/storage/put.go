package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Errors a write returns besides the reservation errors.
var (
	ErrBodyTooLarge = errors.New("the content is larger than the reserved size")
	ErrEmptyBody    = errors.New("the content is empty")
	ErrSizeMismatch = errors.New("the content size does not match the reservation")
	ErrHashMismatch = errors.New("the content hash does not match the expected hash")
)

// PutMeta describes an upload being committed.
type PutMeta struct {
	Uploader         string
	MimeType         string
	RetentionMinutes int64
	SizeMayBeLess    bool
}

// Put writes body as the content of the upload holding reservation id and
// records it. The content is written to a temporary file, synced, and
// renamed to its SHA-256 name; content already stored is kept once. The
// reservation's space becomes used space (or is given back when the content
// was already stored), and the reservation ends. A failed write keeps the
// reservation, so the upload can be retried while it lasts.
func (s *Store) Put(id string, body io.Reader, meta PutMeta) (Object, error) {
	limit, err := s.beginWrite(id)
	if err != nil {
		return Object{}, err
	}
	temp, hash, size, err := s.writeTemp(body, limit)
	if err != nil {
		if endErr := s.endWrite(id); endErr != nil {
			return Object{}, endErr
		}
		return Object{}, err
	}
	res, ok := s.Reservation(id)
	if !ok {
		_ = os.Remove(temp)
		return Object{}, ErrReservationNotFound
	}
	mismatch := res.ExpectedHash != "" && !strings.EqualFold(hash, res.ExpectedHash)
	if (!mismatch || !res.retryHashMismatch) && s.IsHashBlocked(hash) {
		_ = os.Remove(temp)
		return Object{}, s.refuseUpload(id, ErrHashBlocked)
	}
	graceEnd := res.Expires.Add(time.Duration(s.opts.UploadWindowMinutes) * time.Minute)
	now := s.opts.Now()
	if !now.Before(graceEnd) || (!res.UploadExpiry.IsZero() && !now.Before(res.UploadExpiry)) {
		_ = os.Remove(temp)
		return Object{}, s.refuseUpload(id, ErrReservationNotFound)
	}
	if size != limit && !meta.SizeMayBeLess {
		_ = os.Remove(temp)
		_ = s.endWrite(id)
		return Object{}, ErrSizeMismatch
	}
	if mismatch {
		_ = os.Remove(temp)
		if res.retryHashMismatch {
			_ = s.endWrite(id)
		} else {
			return Object{}, s.refuseUpload(id, ErrHashMismatch)
		}
		return Object{}, ErrHashMismatch
	}
	if res.Uploader != "" || !res.UploadExpiry.IsZero() || res.ExpectedHash != "" {
		meta.RetentionMinutes = res.RetentionMinutes
		meta.Uploader = res.Uploader
	}
	if err := s.checkRetention(meta.RetentionMinutes); err != nil && !res.paid {
		_ = os.Remove(temp)
		_ = s.endWrite(id)
		return Object{}, err
	}
	if s.opts.BeforeCommit != nil {
		s.opts.BeforeCommit()
	}
	obj, err := s.commit(id, temp, hash, size, meta)
	if err != nil {
		_ = os.Remove(temp)
		_ = s.endWrite(id)
		return Object{}, err
	}
	return obj, nil
}

// writeTemp copies at most limit bytes of body to a synced temporary file in
// the objects directory and returns its path, SHA-256 and size.
func (s *Store) writeTemp(body io.Reader, limit int64) (string, string, int64, error) {
	file, err := os.CreateTemp(filepath.Join(s.opts.Dir, objectsDirName), ".upload-*")
	if err != nil {
		return "", "", 0, fmt.Errorf("create upload file: %w", err)
	}
	path := file.Name()
	fail := func(err error) (string, string, int64, error) {
		_ = file.Close()
		_ = os.Remove(path)
		return "", "", 0, err
	}
	hasher := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hasher), io.LimitReader(body, limit+1))
	if err != nil {
		return fail(fmt.Errorf("write upload: %w", err))
	}
	if size > limit {
		return fail(ErrBodyTooLarge)
	}
	if size == 0 {
		return fail(ErrEmptyBody)
	}
	if err := file.Sync(); err != nil {
		return fail(fmt.Errorf("sync upload: %w", err))
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", "", 0, fmt.Errorf("close upload: %w", err)
	}
	return path, hex.EncodeToString(hasher.Sum(nil)), size, nil
}

// commit moves a written temporary file into place and records the object,
// all under the accounting lock.
func (s *Store) commit(id, temp, hash string, size int64, meta PutMeta) (Object, error) {
	objectID := id
	if !validObjectID(objectID) {
		var err error
		objectID, err = newObjectID()
		if err != nil {
			return Object{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	res, ok := s.reservations[id]
	if !ok || !res.writing {
		return Object{}, ErrReservationNotFound
	}
	graceEnd := res.expires.Add(time.Duration(s.opts.UploadWindowMinutes) * time.Minute)
	if !now.Before(graceEnd) || (!res.uploadExpiry.IsZero() && !now.Before(res.uploadExpiry)) {
		if err := s.retireUploadLocked(id, res); err != nil {
			return Object{}, err
		}
		return Object{}, ErrReservationNotFound
	}
	if s.blocklistErr != nil {
		if err := s.retireUploadLocked(id, res); err != nil {
			return Object{}, err
		}
		return Object{}, fmt.Errorf("%w: %v", ErrBlocklistUnavailable, s.blocklistErr)
	}
	if _, blocked := s.blocked[hash]; blocked {
		if err := s.retireUploadLocked(id, res); err != nil {
			return Object{}, err
		}
		return Object{}, ErrHashBlocked
	}
	final := s.objectPath(hash)
	newFile := false
	if _, err := os.Lstat(final); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(temp, final); err != nil {
			return Object{}, fmt.Errorf("store upload: %w", err)
		}
		syncDir(filepath.Dir(final))
		newFile = true
	} else if err != nil {
		return Object{}, fmt.Errorf("inspect stored content: %w", err)
	} else {
		_ = os.Remove(temp)
	}
	expiry := now.Add(time.Duration(meta.RetentionMinutes) * time.Minute).Unix()
	if !res.uploadExpiry.IsZero() {
		expiry = res.uploadExpiry.Unix()
	}
	obj := Object{
		ID: objectID, Hash: hash, Size: size, MimeType: meta.MimeType, Uploader: meta.Uploader,
		Created: now.Unix(), Expiry: expiry,
	}
	if err := s.putRecord(obj, res.paid); err != nil {
		if newFile && s.refs[hash] == 0 {
			_ = os.Remove(final)
		}
		return Object{}, fmt.Errorf("record upload: %w", err)
	}
	if s.refs[hash] == 0 {
		s.used += size
	}
	s.refs[hash]++
	s.objects++
	s.dropLocked(id)
	return obj, nil
}

// syncDir makes a rename durable. A failure is ignored: the content file is
// already synced, and some filesystems do not sync directories.
func syncDir(dir string) {
	handle, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = handle.Sync()
	_ = handle.Close()
}

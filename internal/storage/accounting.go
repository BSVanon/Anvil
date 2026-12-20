package storage

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// Errors the space checks return. The API maps each to a coded answer.
var (
	ErrInvalidSize         = errors.New("the file size must be a positive whole number of bytes")
	ErrObjectTooLarge      = errors.New("the file is larger than this node accepts")
	ErrInvalidRetention    = errors.New("the retention period is outside what this node accepts")
	ErrCapReached          = errors.New("this node's storage is full")
	ErrFloorReached        = errors.New("this node's disk is at its free-space floor")
	ErrReservationNotFound = errors.New("the reservation is unknown or has expired")
	ErrReservationBusy     = errors.New("the reservation is already being written")
)

// reservation is space held for one upload until its content is committed,
// it is released, or it expires.
type reservation struct {
	size              int64
	retentionMinutes  int64
	uploader          string
	uploadExpiry      time.Time
	expectedHash      string
	expires           time.Time
	writing           bool
	paid              bool
	retryHashMismatch bool
}

// Reservation is space held for one upload.
type Reservation struct {
	ID                string
	Size              int64
	RetentionMinutes  int64
	Uploader          string
	UploadExpiry      time.Time
	ExpectedHash      string
	Expires           time.Time
	retryHashMismatch bool
	paid              bool
}

// CheckFits reports whether a file of size bytes kept for retention minutes
// would be accepted now: object size, retention bounds, the cap (stored plus
// reserved bytes) and the free-space floor. It reserves nothing.
func (s *Store) CheckFits(size, retentionMinutes int64) error {
	if err := s.checkRetention(retentionMinutes); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked(s.opts.Now())
	return s.checkSpaceLocked(size)
}

// Reserve holds size bytes for an upload until ttl passes. It applies the
// same checks as CheckFits, under the same lock, so concurrent reservations
// never take used plus reserved past the cap.
func (s *Store) Reserve(size, retentionMinutes int64, ttl time.Duration) (Reservation, error) {
	id, err := newReservationID()
	if err != nil {
		return Reservation{}, err
	}
	return s.ReserveUpload(id, size, retentionMinutes, "", time.Time{}, "", ttl)
}

// ReserveHashed holds space for an operator import whose hash is known
// before any source bytes are read.
func (s *Store) ReserveHashed(size, retentionMinutes int64, uploader, expectedHash string, ttl time.Duration) (Reservation, error) {
	id, err := newReservationID()
	if err != nil {
		return Reservation{}, err
	}
	return s.ReserveUpload(id, size, retentionMinutes, uploader, time.Time{}, expectedHash, ttl)
}

// ReserveUpload reserves an object ID and binds every value later trusted by
// /put. expectedHash is optional for the canonical uploader and required by
// the operator CLI path.
func (s *Store) ReserveUpload(id string, size, retentionMinutes int64, uploader string, uploadExpiry time.Time, expectedHash string, ttl time.Duration) (Reservation, error) {
	return s.reserveUpload(id, size, retentionMinutes, uploader, uploadExpiry, expectedHash, ttl, false)
}

// ReservePinnedUpload holds a customer reservation across a hash mismatch.
func (s *Store) ReservePinnedUpload(id string, size, retentionMinutes int64, uploader string, uploadExpiry time.Time, expectedHash string, ttl time.Duration) (Reservation, error) {
	return s.reserveUpload(id, size, retentionMinutes, uploader, uploadExpiry, expectedHash, ttl, true)
}

func (s *Store) reserveUpload(id string, size, retentionMinutes int64, uploader string, uploadExpiry time.Time, expectedHash string, ttl time.Duration, retryHashMismatch bool) (Reservation, error) {
	if err := s.checkRetention(retentionMinutes); err != nil {
		return Reservation{}, err
	}
	if ttl <= 0 {
		return Reservation{}, fmt.Errorf("reservation lifetime must be positive")
	}
	if id == "" {
		return Reservation{}, fmt.Errorf("reservation ID is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	s.expireLocked(now)
	if err := s.checkSpaceLocked(size); err != nil {
		return Reservation{}, err
	}
	if _, exists := s.reservations[id]; exists {
		return Reservation{}, fmt.Errorf("reservation %q already exists", id)
	}
	res := &reservation{
		size: size, retentionMinutes: retentionMinutes, uploader: uploader,
		uploadExpiry: uploadExpiry, expectedHash: expectedHash, expires: now.Add(ttl),
		retryHashMismatch: retryHashMismatch,
	}
	s.reservations[id] = res
	s.reserved += size
	return publicReservation(id, res), nil
}

// Reservation returns a live reservation without changing it.
func (s *Store) Reservation(id string) (Reservation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	s.expireLocked(now)
	res, ok := s.reservations[id]
	if !ok || (!res.writing && !now.Before(res.expires)) {
		return Reservation{}, false
	}
	return publicReservation(id, res), true
}

func publicReservation(id string, res *reservation) Reservation {
	return Reservation{
		ID: id, Size: res.size, RetentionMinutes: res.retentionMinutes,
		Uploader: res.uploader, UploadExpiry: res.uploadExpiry,
		ExpectedHash: res.expectedHash, Expires: res.expires, retryHashMismatch: res.retryHashMismatch,
		paid: res.paid,
	}
}

// Release gives a reservation's space back. Releasing an unknown or already
// finished reservation does nothing.
func (s *Store) Release(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked(id)
}

// ExpireReservations drops every reservation past its lifetime and returns
// how many it dropped. A write still in progress for a dropped reservation
// is refused when it tries to commit.
func (s *Store) ExpireReservations() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.expireLocked(s.opts.Now())
}

func (s *Store) expireLocked(now time.Time) int {
	dropped := 0
	for id, res := range s.reservations {
		if !res.writing && !now.Before(res.expires) && s.retireUploadLocked(id, res) == nil {
			dropped++
		}
	}
	return dropped
}

func (s *Store) dropLocked(id string) {
	if res, ok := s.reservations[id]; ok {
		s.reserved -= res.size
		delete(s.reservations, id)
	}
}

// beginWrite marks a live reservation as being written and returns its size.
func (s *Store) beginWrite(id string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	s.expireLocked(now)
	res, ok := s.reservations[id]
	if !ok {
		return 0, ErrReservationNotFound
	}
	if res.writing {
		return 0, ErrReservationBusy
	}
	if !now.Before(res.expires) {
		return 0, ErrReservationNotFound
	}
	res.writing = true
	return res.size, nil
}

// endWrite clears the writing mark after a failed write while its grace lasts.
// It drops and reports a reservation whose grace deadline has passed.
func (s *Store) endWrite(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if res, ok := s.reservations[id]; ok {
		graceEnd := res.expires.Add(time.Duration(s.opts.UploadWindowMinutes) * time.Minute)
		now := s.opts.Now()
		res.writing = false
		if !now.Before(graceEnd) || (res.paid && !now.Before(res.uploadExpiry)) {
			if err := s.retireUploadLocked(id, res); err != nil {
				return err
			}
			return ErrReservationNotFound
		}
	}
	return nil
}

func (s *Store) checkRetention(minutes int64) error {
	if minutes < s.opts.MinRetentionMinutes || minutes > s.opts.MaxRetentionMinutes {
		return ErrInvalidRetention
	}
	return nil
}

// checkSpaceLocked applies the object-size, cap and floor checks for size
// more bytes. Callers hold s.mu.
func (s *Store) checkSpaceLocked(size int64) error {
	if size <= 0 {
		return ErrInvalidSize
	}
	if size > s.opts.MaxObjectBytes {
		return ErrObjectTooLarge
	}
	if s.used+s.reserved > s.opts.MaxBytes-size {
		return ErrCapReached
	}
	return s.checkDiskSpaceLocked(existingAncestor(s.opts.Dir), size, s.reserved)
}

// CheckDiskSpace checks that an existing directory can accept an auxiliary
// write above the storage floor. It includes uploads reserved on that device.
func (s *Store) CheckDiskSpace(dir string, size int64) error {
	return s.checkAuxiliaryDiskSpace(dir, size, DiskID)
}

func (s *Store) checkAuxiliaryDiskSpace(dir string, size int64, diskID func(string) (uint64, error)) error {
	if err := checkWritableDirectory(dir); err != nil {
		return fmt.Errorf("check write access to directory: %w", err)
	}
	recoveryDisk, err := diskID(dir)
	if err != nil {
		return fmt.Errorf("identify recovery disk: %w", err)
	}
	objectDisk, err := diskID(filepath.Join(s.opts.Dir, objectsDirName))
	if err != nil {
		return fmt.Errorf("identify object disk: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var reserved int64
	if recoveryDisk == objectDisk {
		reserved = s.reserved
	}
	return s.checkDiskSpaceLocked(dir, size, reserved)
}

func (s *Store) checkDiskSpaceLocked(dir string, size, reserved int64) error {
	free, err := s.opts.FreeBytes(dir)
	if err != nil {
		return fmt.Errorf("read free disk space: %w", err)
	}
	// Reserved bytes are not on disk yet, so they still count against the
	// free space the floor protects.
	if free-reserved-size <= s.opts.MinFreeBytes {
		return ErrFloorReached
	}
	return nil
}

func newReservationID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

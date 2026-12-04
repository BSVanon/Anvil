package storage

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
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
	size    int64
	expires time.Time
	writing bool
}

// Reservation is space held for one upload.
type Reservation struct {
	ID      string
	Size    int64
	Expires time.Time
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
	if err := s.checkRetention(retentionMinutes); err != nil {
		return Reservation{}, err
	}
	if ttl <= 0 {
		return Reservation{}, fmt.Errorf("reservation lifetime must be positive")
	}
	id, err := newReservationID()
	if err != nil {
		return Reservation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	s.expireLocked(now)
	if err := s.checkSpaceLocked(size); err != nil {
		return Reservation{}, err
	}
	res := &reservation{size: size, expires: now.Add(ttl)}
	s.reservations[id] = res
	s.reserved += size
	return Reservation{ID: id, Size: size, Expires: res.expires}, nil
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
		if !now.Before(res.expires) {
			s.dropLocked(id)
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
	s.expireLocked(s.opts.Now())
	res, ok := s.reservations[id]
	if !ok {
		return 0, ErrReservationNotFound
	}
	if res.writing {
		return 0, ErrReservationBusy
	}
	res.writing = true
	return res.size, nil
}

// endWrite clears the writing mark after a failed write, so the upload may
// be retried while the reservation lasts.
func (s *Store) endWrite(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if res, ok := s.reservations[id]; ok {
		res.writing = false
	}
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
	free, err := s.opts.FreeDisk()
	if err != nil {
		return fmt.Errorf("read free disk space: %w", err)
	}
	// Reserved bytes are not on disk yet, so they still count against the
	// free space the floor protects.
	if free-s.reserved-size < s.opts.MinFreeBytes {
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

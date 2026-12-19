package storage

import (
	"errors"
	"math"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const paidUploadRetiredPrefix = "st/retired-upload/"

func paidUploadRetiredKey(id string) []byte { return []byte(paidUploadRetiredPrefix + id) }

// TrackPaidUpload marks the reservation before publishing its durable reply.
func (s *Store) TrackPaidUpload(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, ok := s.reservations[id]
	if ok {
		res.paid = true
	}
	return ok
}

// retireUploadLocked records terminal refusals before giving back the hold.
func (s *Store) retireUploadLocked(id string, res *reservation) error {
	if res.paid {
		if err := s.db.Put(paidUploadRetiredKey(id), nil, &opt.WriteOptions{Sync: true}); err != nil {
			return err
		}
	}
	s.dropLocked(id)
	return nil
}

func (s *Store) refuseUpload(id string, refusal error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if res, ok := s.reservations[id]; ok {
		if err := s.retireUploadLocked(id, res); err != nil {
			res.writing = false
			return err
		}
	}
	return refusal
}

// PrunePaidUploadRetirements forgets markers once their result files are
// durably gone. Object deletion never removes a marker.
func (s *Store) PrunePaidUploadRetirements(live map[string]struct{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	iter := s.db.NewIterator(util.BytesPrefix([]byte(paidUploadRetiredPrefix)), nil)
	var batch leveldb.Batch
	for iter.Next() {
		id := strings.TrimPrefix(string(iter.Key()), paidUploadRetiredPrefix)
		if _, ok := live[id]; !ok {
			batch.Delete(iter.Key())
		}
	}
	err := iter.Error()
	iter.Release()
	if err != nil || batch.Len() == 0 {
		return err
	}
	return s.db.Write(&batch, &opt.WriteOptions{Sync: true})
}

// ValidPaidUpload checks the metadata needed to restore a saved upload hold.
func (saved Reservation) ValidPaidUpload() bool {
	if saved.ExpectedHash != "" {
		if _, err := normalizeHash(saved.ExpectedHash); err != nil {
			return false
		}
	}
	return ValidObjectID(saved.ID) && saved.Size > 0 && saved.RetentionMinutes > 0 &&
		saved.Uploader != "" && !saved.UploadExpiry.IsZero() && !saved.Expires.IsZero()
}

// RestorePaidUpload reinstates a space hold already granted to a customer.
// Its bytes count toward new admissions even if the configured cap fell.
// A committed object means the authorization has already been used.
func (s *Store) RestorePaidUpload(saved Reservation) (used bool, err error) {
	if !saved.ValidPaidUpload() {
		return false, errors.New("invalid saved upload reservation")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	used, err = s.db.Has(paidUploadRetiredKey(saved.ID), nil)
	if used || err != nil {
		return used, err
	}
	// A result saved before retirement markers were introduced may still
	// have a committed object. Record its retirement before it can be deleted.
	used, err = s.db.Has(objectKey(saved.ID), nil)
	if used && err == nil {
		err = s.db.Put(paidUploadRetiredKey(saved.ID), nil, &opt.WriteOptions{Sync: true})
	}
	if used || err != nil {
		return used, err
	}
	if _, exists := s.reservations[saved.ID]; exists {
		return false, nil
	}
	if saved.Size > math.MaxInt64-s.reserved || !s.opts.Now().Before(saved.Expires) {
		return false, errors.New("saved upload reservation cannot be restored")
	}
	s.reservations[saved.ID] = &reservation{
		size: saved.Size, retentionMinutes: saved.RetentionMinutes, uploader: saved.Uploader,
		uploadExpiry: saved.UploadExpiry, expectedHash: saved.ExpectedHash, expires: saved.Expires,
		retryHashMismatch: saved.ExpectedHash != "", paid: true,
	}
	s.reserved += saved.Size
	return false, nil
}

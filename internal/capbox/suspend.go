package capbox

import (
	"errors"
	"sort"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// Operator suspend. A suspended box, or every box of a suspended owner,
// refuses sends with the same answer as an unknown box. Messages already
// stored stay in the owner's messagebox until they are acknowledged or their
// TTL ends. Suspension reads no content: it is one key per box or owner,
// apart from the owner-managed record.

// SuspendBox suspends one box.
func (s *Store) SuspendBox(id string) error { return s.setBoxSuspended(id, true) }

// ResumeBox lifts a box suspension.
func (s *Store) ResumeBox(id string) error { return s.setBoxSuspended(id, false) }

// SuspendOwner suspends every box of owner, present and future: a suspended
// owner cannot create boxes either.
func (s *Store) SuspendOwner(owner string) error { return s.setOwnerSuspended(owner, true) }

// ResumeOwner lifts an owner suspension.
func (s *Store) ResumeOwner(owner string) error { return s.setOwnerSuspended(owner, false) }

// OwnerSuspended reports whether the operator has suspended owner. It reads
// only the suspension marker and does not expose any box data.
func (s *Store) OwnerSuspended(owner string) bool { return s.has(suspendOwnerKey(owner)) }

func (s *Store) setBoxSuspended(id string, suspended bool) error {
	if !validID(id) {
		return ErrNotFound
	}
	if _, ok, err := s.getRecord(id); err != nil {
		return err
	} else if !ok {
		return ErrNotFound
	}
	if suspended {
		return s.db.Put(suspendBoxKey(id), formatUnix(s.now()), nil)
	}
	return s.db.Delete(suspendBoxKey(id), nil)
}

func (s *Store) setOwnerSuspended(owner string, suspended bool) error {
	if !validOwner(owner) {
		return ErrInvalidOwner
	}
	if suspended {
		return s.db.Put(suspendOwnerKey(owner), formatUnix(s.now()), nil)
	}
	return s.db.Delete(suspendOwnerKey(owner), nil)
}

// AdminBox is the operator's view of a box. It holds no content, secret,
// secret hash, bound key or usage.
type AdminBox struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Owner          string `json:"owner"`
	Mode           string `json:"mode"`
	CreatedAt      int64  `json:"created_at"`
	ExpiresAt      int64  `json:"expires_at,omitempty"`
	Revoked        bool   `json:"revoked"`
	Expired        bool   `json:"expired"`
	Suspended      bool   `json:"suspended"`
	OwnerSuspended bool   `json:"owner_suspended"`
}

// AdminList is every box and every suspended owner, in key order.
type AdminList struct {
	Boxes           []AdminBox `json:"boxes"`
	SuspendedOwners []string   `json:"suspended_owners"`
	// PoolBytes is the bytes every claim pool holds, against its caps.
	PoolBytes PoolTotals `json:"pool_bytes"`
}

// AdminList lists every box for the operator.
func (s *Store) AdminList() (AdminList, error) {
	out := AdminList{Boxes: []AdminBox{}, SuspendedOwners: []string{}}
	owners, err := s.suspendedOwners()
	if err != nil {
		return out, err
	}
	out.SuspendedOwners = owners
	if out.PoolBytes, err = s.PoolTotals(); err != nil {
		return out, err
	}
	suspendedOwner := make(map[string]bool, len(owners))
	for _, owner := range owners {
		suspendedOwner[owner] = true
	}
	now := s.now()
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixBox)), nil)
	defer iter.Release()
	for iter.Next() {
		id := strings.TrimPrefix(string(iter.Key()), prefixBox)
		rec, ok, err := s.getRecord(id)
		if err != nil {
			return out, err
		}
		if !ok {
			continue
		}
		out.Boxes = append(out.Boxes, AdminBox{
			ID: rec.ID, Kind: rec.Kind, Owner: rec.Owner, Mode: rec.Mode, CreatedAt: rec.CreatedAt,
			ExpiresAt: rec.ExpiresAt, Revoked: rec.RevokedAt != 0, Expired: rec.expired(now),
			Suspended: s.has(suspendBoxKey(rec.ID)), OwnerSuspended: suspendedOwner[rec.Owner],
		})
	}
	return out, iter.Error()
}

func (s *Store) suspendedOwners() ([]string, error) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixSuspendOw)), nil)
	defer iter.Release()
	owners := []string{}
	for iter.Next() {
		owners = append(owners, strings.TrimPrefix(string(iter.Key()), prefixSuspendOw))
	}
	if err := iter.Error(); err != nil && !errors.Is(err, leveldb.ErrNotFound) {
		return nil, err
	}
	sort.Strings(owners)
	return owners, nil
}

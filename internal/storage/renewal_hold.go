package storage

import (
	"context"
	"errors"
	"sync"
)

// RenewalHold is an object's advert lock held by a renewal from before its
// charge until its request ends, so a paid renewal is never refused after
// payment by a concurrent renewal, the expiry sweep or an operator takedown.
type RenewalHold struct {
	s    *Store
	id   string
	once sync.Once
}

// ReserveRenewal takes the object's advert lock for a renewal that is about
// to be charged, waiting up to renewBusyWait for a concurrent holder. It
// returns the object as then stored. ErrAdvertisementBusy means the lock
// stayed held; ErrRenewalPending means a renewal is recorded as pending and
// waits for the retry pass. Every error leaves the lock not held, so the
// caller refuses without taking payment. After a nil error the caller must
// Release the hold.
func (s *Store) ReserveRenewal(ctx context.Context, id string) (Object, *RenewalHold, error) {
	obj, _, err := s.beginRenewal(ctx, id)
	if err != nil {
		return Object{}, nil, err
	}
	if obj.PendingAdvertOutpoint != "" {
		s.endAdvert(id)
		return Object{}, nil, ErrRenewalPending
	}
	return obj, &RenewalHold{s: s, id: id}, nil
}

// Release frees the advert lock. It is idempotent. A takedown marked while
// the lock was held wakes the retry pass, which then completes it.
func (h *RenewalHold) Release() {
	if h == nil {
		return
	}
	h.once.Do(func() { h.s.endAdvert(h.id) })
}

// CheckHeldRenewal refuses, before the charge, the held renewal by requester
// for seconds that RenewHeldBy would refuse with ErrRenewalNeedsListing: on a
// store that does not list, a file with advert state from when it listed. A
// retry that a lost-renewal marker answers is not refused. Any other error is
// a failed read.
func (s *Store) CheckHeldRenewal(hold *RenewalHold, requester string, seconds int64) error {
	if hold == nil || hold.s != s {
		return errors.New("renewal is not held")
	}
	obj, err := s.takedownObject(hold.id)
	if err != nil {
		return err
	}
	pending := Advertisement{Outpoint: obj.PendingAdvertOutpoint}
	if s.unlistedRenewalRefused(obj, pending, requester, func(start int64) int64 { return start + seconds }) {
		return ErrRenewalNeedsListing
	}
	return nil
}

// RenewHeldBy renews the held object for seconds past the expiry it has now.
// It does not refuse a takedown marked after the charge: the renewal was paid
// while the object was live, and the takedown runs when the hold is released.
// It never releases the hold.
func (s *Store) RenewHeldBy(ctx context.Context, advertiser *Advertiser, hold *RenewalHold, requester string, seconds int64) (prev, renewedExpiry int64, keep bool, err error) {
	if hold == nil || hold.s != s {
		return 0, 0, false, errors.New("renewal is not held")
	}
	obj, err := s.takedownObject(hold.id)
	if err != nil {
		return 0, 0, true, err
	}
	pending := Advertisement{Outpoint: obj.PendingAdvertOutpoint, BEEF: append([]byte(nil), obj.PendingAdvertBEEF...)}
	if s.Listing() && pending.Outpoint == "" && (obj.AdvertOutpoint == "" || len(obj.AdvertBEEF) == 0) {
		return 0, 0, true, ErrOldAdvertUnavailable
	}
	return s.renewLocked(ctx, advertiser, obj, pending, requester, func(o Object) int64 { return o.Expiry + seconds }, true)
}

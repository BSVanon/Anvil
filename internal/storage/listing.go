package storage

import (
	"errors"
	"os"
)

// Listing. A node that lists its files mints a UHRP advert for each one
// (AdvertiseObject) and spends it forward on every renewal. A node that does
// not list them stores and serves files at /cdn without minting any advert:
// the advertiser installed with SetAdvertiser still recovers, submits and
// admits adverts already made (a crashed mint, a pending submit) and revokes
// them on a takedown, but AdvertiseObject and the retry pass mint no new
// advert. A renewal extends the term, with no advert, of a file that has no
// advert state; one that has advert state from when the store listed is
// refused (ErrRenewalNeedsListing). An advert already out keeps the expiry it
// carries and lapses then.

// ErrRenewalNeedsListing refuses, on a store that does not list, a renewal of
// a file with advert state from when it listed (hasAdvertState). Extending
// its term with no advert would leave its advert chain behind the term: a
// successor signed for it earlier is recognised only by an expiry later than
// the term (isRenewalSuccessor), so once listing returns a renewal would
// spend the old advert again and fail after its charge. Such a file renews
// again once the store lists.
var ErrRenewalNeedsListing = errors.New("renewal of a file with a listing-era advert needs listing")

// SetListing sets whether the store mints new UHRP adverts. A store lists by
// default.
func (s *Store) SetListing(lists bool) {
	s.mu.Lock()
	s.unlisted = !lists
	s.mu.Unlock()
	s.wakeAdvertRetry()
}

// Listing reports whether the store mints new UHRP adverts.
func (s *Store) Listing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.unlisted
}

// noteUnlistedChecked records that the object's wallet recovery came back
// with nothing to adopt while the store does not list. Nothing mints for it
// after that, so the retry pass need not ask the wallet again
// (skipUnlistedLocked).
func (s *Store) noteUnlistedChecked(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.unlisted {
		return
	}
	if s.unlistedChecked == nil {
		s.unlistedChecked = make(map[string]bool)
	}
	s.unlistedChecked[id] = true
}

// skipUnlistedLocked reports, with s.mu held, that the retry pass can pass
// over obj: the store does not list, obj has no pending advert or takedown,
// and its wallet recovery already came back empty.
func (s *Store) skipUnlistedLocked(obj Object) bool {
	return s.unlisted && !obj.Takedown && obj.PendingAdvertOutpoint == "" && s.unlistedChecked[obj.ID]
}

// hasAdvertState reports whether a renewal of o, with pending its pending
// advert, may meet an advert from when the store listed: a recorded current
// advert, a pending advert, a renewal noted in flight
// (PendingRenewalUploader) or an unanswered-renewal marker. On a store that
// does not list such a renewal is refused before any charge
// (unlistedRenewalRefused); a file with none of them is extended with no
// wallet read (renewLocked), and the advert pass still recovers a listing-era
// mint left in the wallet. An operator renewal noted in flight leaves
// PendingRenewalUploader empty, but it is only noted while the file has a
// current advert, which this already reads.
func (o Object) hasAdvertState(pending Advertisement) bool {
	return pending.Outpoint != "" || o.AdvertOutpoint != "" || o.PendingAdvertOutpoint != "" ||
		o.PendingRenewalUploader != "" || len(o.UnansweredRenewals) > 0
}

// unlistedRenewalRefused reports that a renewal of obj by requester, whose
// target from a starting expiry is targetFrom, is refused with
// ErrRenewalNeedsListing: the store does not list, obj has advert state, and
// no lost-renewal marker answers the request (that retry is still answered,
// renewLocked).
func (s *Store) unlistedRenewalRefused(obj Object, pending Advertisement, requester string, targetFrom func(start int64) int64) bool {
	if s.Listing() || !obj.hasAdvertState(pending) {
		return false
	}
	_, answered := obj.lostRenewalMarker(requester, targetFrom, s.opts.Now())
	return !answered
}

// extendUnlisted moves the object's expiry to expiry with no advert, for a
// renewal, while the store does not list, of a file with no advert state. A
// takedown marked meanwhile is refused unless allowTakedown, as
// recordPendingAdvert does.
func (s *Store) extendUnlisted(id string, expiry int64, allowTakedown bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	if obj.Takedown && !allowTakedown {
		return ErrTakedown
	}
	obj.Expiry = expiry
	if err := s.writeObject(obj); err != nil {
		return err
	}
	s.emit(EventRenewed, obj)
	return nil
}

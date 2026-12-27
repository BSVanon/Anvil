package storage

import "os"

// Listing. A node that lists its files mints a UHRP advert for each one
// (AdvertiseObject) and spends it forward on every renewal. A node that does
// not list them stores and serves files at /cdn without minting any advert:
// the advertiser installed with SetAdvertiser still recovers, submits and
// admits adverts already made (a crashed mint, a pending submit) and revokes
// them on a takedown, but AdvertiseObject and the retry pass mint no new
// advert and a renewal extends the file's term with no advert. An advert
// already out keeps the expiry it carries and lapses then.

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
// (PendingRenewalUploader) or an unanswered-renewal marker. Such a file keeps
// the wallet recovery a renewal ran in v3.10.2 for an advertised file, so no
// payer is worse off than there (v3.10.2 charged a renewal only for a file
// with a current advert). A file with none of them on a store that does not
// list is extended with no wallet read (renewLocked); the advert pass still
// recovers a listing-era mint left in the wallet. An operator renewal noted in
// flight leaves PendingRenewalUploader empty, but it is only noted while the
// file has a current advert to spend, which this already reads.
func (o Object) hasAdvertState(pending Advertisement) bool {
	return pending.Outpoint != "" || o.AdvertOutpoint != "" || o.PendingAdvertOutpoint != "" ||
		o.PendingRenewalUploader != "" || len(o.UnansweredRenewals) > 0
}

// extendUnlisted moves the object's expiry to expiry with no advert, for a
// renewal while the store does not list. A takedown marked meanwhile is
// refused unless allowTakedown, as recordPendingAdvert does.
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

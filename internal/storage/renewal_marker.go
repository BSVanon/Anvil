package storage

import (
	"os"
	"time"
)

// unansweredRenewalWindow is how long an admitted renewal whose answer was
// lost waits for the retry it was made for. After it, the next write to the
// object drops the marker and a matching retry is a real renewal.
const unansweredRenewalWindow = 24 * time.Hour

// answersLostRenewal reports whether a renewal asked by requester (a BRC-31
// identity, or "" for the operator) for term seconds is the retry of the
// renewal the marker records: same requester, same term, within the window.
func (o Object) answersLostRenewal(requester string, term int64, now time.Time) bool {
	return o.UnansweredRenewalExpiry != 0 && !o.unansweredRenewalStale(now) &&
		o.UnansweredRenewalUploader == requester &&
		o.UnansweredRenewalExpiry-o.UnansweredRenewalPrevExpiry == term
}

func (o Object) unansweredRenewalStale(now time.Time) bool {
	return o.UnansweredRenewalExpiry != 0 && now.Sub(time.Unix(o.UnansweredRenewalSetAt, 0)) > unansweredRenewalWindow
}

// markUnansweredRenewal records the admitted renewal (the object's current
// expiry over the one it replaced) for the requester noted before the wallet
// acted. One marker per object: a new one replaces any older one.
func (o *Object) markUnansweredRenewal(now time.Time) {
	o.UnansweredRenewalExpiry, o.UnansweredRenewalPrevExpiry = o.Expiry, o.PendingRenewalPrevExpiry
	o.UnansweredRenewalUploader, o.UnansweredRenewalSetAt = o.PendingRenewalUploader, now.Unix()
}

func (o *Object) clearUnansweredRenewal() {
	o.UnansweredRenewalExpiry, o.UnansweredRenewalPrevExpiry = 0, 0
	o.UnansweredRenewalUploader, o.UnansweredRenewalSetAt = "", 0
}

// noteRenewalRequester durably names who asked for the renewal about to be
// minted, so the retry pass can mark a successor whose answer was lost with
// its requester. The caller holds the object's advert lock.
func (s *Store) noteRenewalRequester(id, requester string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	if obj.PendingRenewalUploader == requester {
		return nil
	}
	obj.PendingRenewalUploader = requester
	return s.writeObject(obj)
}

// acknowledgeRenewal clears the unanswered-renewal marker; the caller holds
// the object's advert lock and carries the marker's expiries in its answer.
func (s *Store) acknowledgeRenewal(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	obj.clearUnansweredRenewal()
	return s.writeObject(obj)
}

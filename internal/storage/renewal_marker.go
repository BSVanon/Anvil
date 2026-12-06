package storage

import (
	"os"
	"time"
)

// unansweredRenewalWindow is how long an admitted renewal whose answer was
// lost waits for the retry it was made for. After it, the next write to the
// object drops the marker and a matching retry is a real renewal.
const unansweredRenewalWindow = 24 * time.Hour

// maxUnansweredRenewals bounds the markers one object keeps. A fifth lost
// renewal drops the oldest marker: that one's retry is then a fresh paid
// renewal.
const maxUnansweredRenewals = 4

// RenewalMarker records one renewal the retry pass admitted that no /renew
// answer has carried yet: the expiry it reached over the one it replaced
// (their difference is the term), who asked for it ("" for the operator) and
// when it was set.
type RenewalMarker struct {
	Expiry     int64  `json:"expiry"`
	PrevExpiry int64  `json:"prev_expiry"`
	Uploader   string `json:"uploader,omitempty"`
	SetAt      int64  `json:"set_at"`
}

func (m RenewalMarker) stale(now time.Time) bool {
	return now.Sub(time.Unix(m.SetAt, 0)) > unansweredRenewalWindow
}

// lostRenewalMarker returns the index of the oldest live marker a renewal
// asked by requester (a BRC-31 identity, or "" for the operator) for term
// seconds answers: same requester, same term, within the window.
func (o Object) lostRenewalMarker(requester string, term int64, now time.Time) (int, bool) {
	for i, m := range o.UnansweredRenewals {
		if !m.stale(now) && m.Uploader == requester && m.Expiry-m.PrevExpiry == term {
			return i, true
		}
	}
	return 0, false
}

// markUnansweredRenewal appends the admitted renewal (the object's current
// expiry over the one it replaced) for the requester noted before the wallet
// acted. It never replaces an unmatched marker; at the cap the oldest goes.
func (o *Object) markUnansweredRenewal(now time.Time) {
	o.UnansweredRenewals = append(o.UnansweredRenewals, RenewalMarker{
		Expiry: o.Expiry, PrevExpiry: o.PendingRenewalPrevExpiry, Uploader: o.PendingRenewalUploader, SetAt: now.Unix(),
	})
	if n := len(o.UnansweredRenewals); n > maxUnansweredRenewals {
		o.UnansweredRenewals = append([]RenewalMarker(nil), o.UnansweredRenewals[n-maxUnansweredRenewals:]...)
	}
}

// dropStaleRenewals removes the markers whose day has passed.
func (o *Object) dropStaleRenewals(now time.Time) {
	var kept []RenewalMarker
	for _, m := range o.UnansweredRenewals {
		if !m.stale(now) {
			kept = append(kept, m)
		}
	}
	o.UnansweredRenewals = kept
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

// acknowledgeRenewal consumes marker from the object's list; the caller holds
// the object's advert lock and carries the marker's expiries in its answer.
func (s *Store) acknowledgeRenewal(id string, marker RenewalMarker) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	for i, m := range obj.UnansweredRenewals {
		if m == marker {
			rest := append([]RenewalMarker(nil), obj.UnansweredRenewals[:i]...)
			obj.UnansweredRenewals = append(rest, obj.UnansweredRenewals[i+1:]...)
			break
		}
	}
	if len(obj.UnansweredRenewals) == 0 {
		obj.UnansweredRenewals = nil
	}
	return s.writeObject(obj)
}

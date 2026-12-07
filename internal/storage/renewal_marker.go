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
// asked by requester (a BRC-31 identity, or "" for the operator) answers: same
// requester, within the window, and the renewal's target computed from the
// expiry the marked renewal started from (targetFrom) is the marker's expiry.
func (o Object) lostRenewalMarker(requester string, targetFrom func(start int64) int64, now time.Time) (int, bool) {
	for i, m := range o.UnansweredRenewals {
		if !m.stale(now) && m.Uploader == requester && targetFrom(m.PrevExpiry) == m.Expiry {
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

// adoptedRenewalTerm is the term of the renewal this request would otherwise
// adopt as its own: one the wallet signed that the node has not recorded
// (recovered, with its expiry), or one recorded as pending whose submit
// failed. A pending first advert is not a renewal. For a recovered renewal o
// must be the copy read before recovery recorded it (o.Expiry is then the
// expiry the renewal replaced); the caller's obj is that copy.
func (o Object) adoptedRenewalTerm(recovered bool, recoveredExpiry int64) (int64, bool) {
	if recovered {
		return recoveredExpiry - o.Expiry, true
	}
	if o.PendingAdvertOutpoint != "" && o.PendingRenewalPrevExpiry != 0 {
		return o.PendingAdvertExpiry - o.PendingRenewalPrevExpiry, true
	}
	return 0, false
}

// adoptedRenewalPrev is the expiry the adopted renewal replaced: a recovered
// one has not moved the object yet, a pending one already has.
func (o Object) adoptedRenewalPrev(recovered bool) int64 {
	if recovered {
		return o.Expiry
	}
	return o.PendingRenewalPrevExpiry
}

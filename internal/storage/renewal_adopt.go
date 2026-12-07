package storage

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrRenewalPending reports that a renewal of the object is recorded as
// pending (its overlay submit failed) and waits for the retry pass. The
// object has no current advert until then, so a renewal asked now is refused
// to be retried.
var ErrRenewalPending = errors.New("a renewal of the object is pending")

var errRenewalNotLater = errors.New("the renewal does not extend the object's expiry")

// renewBusyWait bounds how long a renewal waits for the object's advert lock
// (a concurrent renewal, or the retry pass) before it reports
// ErrAdvertisementBusy.
const (
	renewBusyWait = 2 * time.Second
	renewBusyPoll = 10 * time.Millisecond
)

// beginRenewal takes the object's advert lock for a renewal, waiting up to
// renewBusyWait for it: a renewal already charged is rarely lost to a lock
// that is about to be released.
func (s *Store) beginRenewal(ctx context.Context, id string) (Object, Advertisement, error) {
	deadline := time.Now().Add(renewBusyWait)
	for {
		obj, pending, err := s.beginAdvert(id, true)
		if !errors.Is(err, ErrAdvertisementBusy) || time.Now().After(deadline) {
			return obj, pending, err
		}
		select {
		case <-ctx.Done():
			return obj, pending, ctx.Err()
		case <-time.After(renewBusyPoll):
		}
	}
}

// adoptOtherRenewal submits and admits the renewal (pending, or recovered
// from the wallet) that this request was not made for, with the unanswered
// marker, so the retry it was made for still gets its answer once. It
// returns the object as admitted.
func (s *Store) adoptOtherRenewal(ctx context.Context, advertiser *Advertiser, id string, pending Advertisement, allowTakedown bool) (Object, error) {
	if err := advertiser.Submit(ctx, pending); err != nil {
		return Object{}, err
	}
	obj, err := s.admitPendingAdvert(id, pending, false, allowTakedown)
	if err != nil {
		return Object{}, fmt.Errorf("record admitted UHRP renewal: %w", err)
	}
	return obj, nil
}

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	advertRetryInitial = time.Second
	advertRetryMaximum = time.Minute
)

// ErrOldAdvertUnavailable reports a renewal of an object that has no current
// advert to spend.
var ErrOldAdvertUnavailable = errors.New("old UHRP advertisement is unavailable")

var ErrAdvertisementBusy = errors.New("the object's advertisement is already being processed")

// Advertisement is a finalized on-chain availability transaction.
type Advertisement struct {
	Outpoint string
	BEEF     []byte
}

// SetAdvertiser installs the wallet and submit path used by startup and
// background reconciliation. Passing nil leaves reconciliation dormant.
func (s *Store) SetAdvertiser(advertiser *Advertiser) {
	s.mu.Lock()
	s.advertiser = advertiser
	s.mu.Unlock()
	s.wakeAdvertRetry()
}

// AdvertiseObject mints an object's first advert when needed, records the
// finalized transaction durably, and only then submits it. keep is true once
// the object must be kept even if this call returns an error.
func (s *Store) AdvertiseObject(ctx context.Context, advertiser *Advertiser, id string) (keep bool, err error) {
	obj, pending, err := s.beginAdvert(id, false)
	if err != nil {
		return errors.Is(err, ErrAdvertisementBusy), err
	}
	defer func() {
		s.endAdvert(id)
		if keep && err != nil {
			s.wakeAdvertRetry()
		}
	}()
	pending, _, _, err = s.recoverWalletAdvert(ctx, advertiser, obj, pending, false)
	if err != nil {
		return true, err
	}
	if pending.Outpoint == "" && obj.AdvertOutpoint != "" {
		return true, nil
	}
	if pending.Outpoint == "" {
		pending, keep, err = advertiser.Mint(ctx, obj)
		if err != nil {
			return keep, err
		}
		if err = s.recordPendingAdvert(id, pending, obj.Expiry, false, false); err != nil {
			return true, fmt.Errorf("record pending UHRP advertisement: %w", err)
		}
	} else {
		keep = true
	}
	if err = advertiser.Submit(ctx, pending); err != nil {
		return true, err
	}
	if _, err = s.admitPendingAdvert(id, pending, false, false); err != nil {
		return true, fmt.Errorf("record admitted UHRP advertisement: %w", err)
	}
	return true, nil
}

// RenewObject finalizes a transaction spending the current advert. The new
// advert and expiry replace the spent advert as pending before submission.
// requester is who asked: the uploader's BRC-31 identity, or "" for the
// operator.
func (s *Store) RenewObject(ctx context.Context, advertiser *Advertiser, id, requester string, expiry int64) (renewedExpiry int64, keep bool, err error) {
	_, renewedExpiry, keep, err = s.renewObject(ctx, advertiser, id, requester, func(Object) int64 { return expiry })
	return renewedExpiry, keep, err
}

// RenewObjectBy renews an object for seconds past the expiry it has under the
// advert lock, so two renewals each extend it. prev is that expiry.
func (s *Store) RenewObjectBy(ctx context.Context, advertiser *Advertiser, id, requester string, seconds int64) (prev, renewedExpiry int64, keep bool, err error) {
	return s.renewObject(ctx, advertiser, id, requester, func(obj Object) int64 { return obj.Expiry + seconds })
}

func (s *Store) renewObject(ctx context.Context, advertiser *Advertiser, id, requester string, target func(Object) int64) (prev, renewedExpiry int64, keep bool, err error) {
	obj, pending, err := s.beginRenewal(ctx, id)
	if err != nil {
		return 0, 0, errors.Is(err, ErrAdvertisementBusy), err
	}
	defer func() {
		s.endAdvert(id)
	}()
	return s.renewLocked(ctx, advertiser, obj, pending, requester, target, false)
}

// renewLocked is the renewal itself, run with the object's advert lock held by
// the caller (which also releases it). allowTakedown lets a renewal that was
// charged while the object was live finish when a takedown is marked
// meanwhile; the takedown runs once the lock is released.
func (s *Store) renewLocked(ctx context.Context, advertiser *Advertiser, obj Object, pending Advertisement, requester string, target func(Object) int64, allowTakedown bool) (prev, renewedExpiry int64, keep bool, err error) {
	id := obj.ID
	prev = obj.Expiry
	// The requested expiry as it is computed from a given starting expiry: a
	// pending or admitted renewal has already moved obj.Expiry, so a retry is
	// compared from the expiry that renewal started from.
	targetFrom := func(start int64) int64 {
		from := obj
		from.Expiry = start
		return target(from)
	}
	if i, found := obj.lostRenewalMarker(requester, targetFrom, s.opts.Now()); found {
		marker := obj.UnansweredRenewals[i]
		// The retry pass admitted this requester's renewal of this term and
		// its answer was lost: this request carries it, and the marker is
		// cleared under the advert lock. Any other renewal is a real one and
		// leaves the marker for the retry it was made for.
		if err = s.acknowledgeRenewal(id, marker); err != nil {
			return prev, 0, true, fmt.Errorf("acknowledge recovered UHRP renewal: %w", err)
		}
		return marker.PrevExpiry, marker.Expiry, true, nil
	}
	var recovered bool
	pending, renewedExpiry, recovered, err = s.recoverWalletAdvert(ctx, advertiser, obj, pending, allowTakedown)
	if err != nil {
		return prev, 0, true, err
	}
	if term, adopted := obj.adoptedRenewalTerm(recovered, renewedExpiry); adopted {
		adoptedPrev := obj.adoptedRenewalPrev(recovered)
		if obj.PendingRenewalUploader == requester && term == targetFrom(adoptedPrev)-adoptedPrev {
			prev = adoptedPrev
		} else {
			// A renewal whose answer was lost (a wallet result, or a failed
			// submit) is waiting for the retry pass, and this request is not
			// the one it was made for. Adopt it with the unanswered marker,
			// so that retry still gets its answer once, and renew for real
			// from its expiry.
			if obj, err = s.adoptOtherRenewal(ctx, advertiser, id, pending, allowTakedown); err != nil {
				return prev, renewedExpiry, true, err
			}
			prev, pending, renewedExpiry = obj.Expiry, Advertisement{}, 0
		}
	}
	if pending.Outpoint == "" {
		expiry := target(obj)
		if expiry <= obj.Expiry {
			return prev, 0, true, errRenewalNotLater
		}
		if err = s.noteRenewalRequester(id, requester); err != nil {
			return prev, 0, true, fmt.Errorf("record UHRP renewal requester: %w", err)
		}
		pending, keep, err = advertiser.MintRenewal(ctx, obj, expiry)
		if err != nil {
			return prev, 0, keep, err
		}
		renewedExpiry = expiry
		if err = s.recordPendingAdvert(id, pending, renewedExpiry, true, allowTakedown); err != nil {
			return prev, 0, true, fmt.Errorf("record pending UHRP renewal: %w", err)
		}
	} else {
		keep = true
	}
	if err = advertiser.Submit(ctx, pending); err != nil {
		return prev, renewedExpiry, true, err
	}
	if _, err = s.admitPendingAdvert(id, pending, true, allowTakedown); err != nil {
		return prev, renewedExpiry, true, fmt.Errorf("record admitted UHRP renewal: %w", err)
	}
	return prev, renewedExpiry, true, nil
}

func (s *Store) beginAdvert(id string, renewal bool) (Object, Advertisement, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.advertising[id] {
		return Object{}, Advertisement{}, ErrAdvertisementBusy
	}
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return Object{}, Advertisement{}, err
	}
	if obj.Takedown {
		return Object{}, Advertisement{}, ErrTakedown
	}
	pending := Advertisement{Outpoint: obj.PendingAdvertOutpoint, BEEF: append([]byte(nil), obj.PendingAdvertBEEF...)}
	if renewal && pending.Outpoint == "" && (obj.AdvertOutpoint == "" || len(obj.AdvertBEEF) == 0) {
		return Object{}, Advertisement{}, ErrOldAdvertUnavailable
	}
	s.advertising[id] = true
	return obj, pending, nil
}

func (s *Store) endAdvert(id string) {
	s.mu.Lock()
	delete(s.advertising, id)
	obj, ok, _ := s.getObject(id)
	wake := ok && obj.Takedown
	s.mu.Unlock()
	if wake {
		s.wakeAdvertRetry()
	}
}

// recoverWalletAdvert is the single recovery gate used before either initial
// minting or renewal. A spendable wallet output wins over creating a new
// action, including when reconciliation discovers an unrecorded successor.
func (s *Store) recoverWalletAdvert(ctx context.Context, advertiser *Advertiser, obj Object, pending Advertisement, allowTakedown bool) (Advertisement, int64, bool, error) {
	if pending.Outpoint != "" {
		return pending, obj.PendingAdvertExpiry, false, nil
	}
	found, ok, err := advertiser.findWalletAdvertisement(ctx, obj)
	if err != nil {
		return Advertisement{}, 0, false, err
	}
	if !ok {
		return Advertisement{}, 0, false, nil
	}
	expiry := obj.Expiry
	replacesCurrent := obj.AdvertOutpoint != ""
	if replacesCurrent {
		expiry = found.Expiry
	}
	if err := s.recordPendingAdvert(obj.ID, found.Advertisement, expiry, replacesCurrent, allowTakedown); err != nil {
		return Advertisement{}, 0, true, fmt.Errorf("record recovered UHRP advertisement: %w", err)
	}
	return found.Advertisement, expiry, true, nil
}

// recordPendingAdvert stores the pending advert. A takedown marked meanwhile
// is an error unless allowTakedown: a renewal charged while the object was
// live finishes, and the takedown runs when its advert lock is released.
func (s *Store) recordPendingAdvert(id string, advert Advertisement, expiry int64, replacesCurrent, allowTakedown bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return err
	}
	obj.PendingAdvertOutpoint = advert.Outpoint
	obj.PendingAdvertBEEF = append([]byte(nil), advert.BEEF...)
	obj.PendingAdvertExpiry = expiry
	if replacesCurrent {
		obj.PendingRenewalPrevExpiry = obj.Expiry
		obj.AdvertOutpoint = ""
		obj.AdvertBEEF = nil
		obj.Expiry = expiry
	}
	if err := s.writeObject(obj); err != nil {
		return err
	}
	if obj.Takedown && !allowTakedown {
		return ErrTakedown
	}
	return nil
}

// admitPendingAdvert makes the pending advert current. answered is false
// when the retry pass admits it: a renewal admitted that way is marked
// unanswered until a /renew answer carries its expiry (renewObject).
func (s *Store) admitPendingAdvert(id string, advert Advertisement, answered, allowTakedown bool) (Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, ok, err := s.getObject(id)
	if err != nil || !ok {
		if err == nil {
			err = os.ErrNotExist
		}
		return Object{}, err
	}
	if obj.PendingAdvertOutpoint != advert.Outpoint {
		return Object{}, errors.New("pending UHRP advertisement changed")
	}
	if obj.Takedown && !allowTakedown {
		return Object{}, ErrTakedown
	}
	obj.AdvertOutpoint = obj.PendingAdvertOutpoint
	obj.AdvertBEEF = append([]byte(nil), obj.PendingAdvertBEEF...)
	if obj.PendingAdvertExpiry > 0 {
		obj.Expiry = obj.PendingAdvertExpiry
	}
	if !answered && obj.PendingRenewalPrevExpiry != 0 {
		obj.markUnansweredRenewal(s.opts.Now())
	}
	obj.PendingRenewalPrevExpiry, obj.PendingRenewalUploader = 0, ""
	obj.PendingAdvertOutpoint = ""
	obj.PendingAdvertBEEF = nil
	obj.PendingAdvertExpiry = 0
	if err := s.writeObject(obj); err != nil {
		return Object{}, err
	}
	return obj, nil
}

// writeObject stores the object with a synced write. A marker whose day has
// passed is dropped by the write.
func (s *Store) writeObject(obj Object) error {
	obj.dropStaleRenewals(s.opts.Now())
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	return s.db.Put(objectKey(obj.ID), raw, &opt.WriteOptions{Sync: true})
}

// RetryAdvertisements reconciles pending transactions and committed objects
// that have no advert. It is exported for deterministic maintenance tests.
func (s *Store) RetryAdvertisements(ctx context.Context, advertiser *Advertiser) (bool, error) {
	candidates, err := s.advertCandidates()
	if err != nil {
		return false, err
	}
	var firstErr error
	for _, candidate := range candidates {
		var err error
		if candidate.takedown {
			err = s.TakedownObject(ctx, advertiser, candidate.id)
		} else {
			_, err = s.AdvertiseObject(ctx, advertiser, candidate.id)
		}
		if errors.Is(err, ErrAdvertisementBusy) {
			continue
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return len(candidates) > 0, firstErr
}

type advertCandidate struct {
	id       string
	takedown bool
}

func (s *Store) advertCandidates() ([]advertCandidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixObject)), nil)
	defer iter.Release()
	now := s.opts.Now()
	var candidates []advertCandidate
	for iter.Next() {
		var obj Object
		if err := json.Unmarshal(iter.Value(), &obj); err != nil {
			return nil, err
		}
		if obj.Takedown || !obj.Expired(now) {
			candidates = append(candidates, advertCandidate{id: obj.ID, takedown: obj.Takedown})
		}
	}
	return candidates, iter.Error()
}

func (s *Store) runAdvertRetry() {
	defer close(s.advertDone)
	delay := time.Duration(0)
	backoff := advertRetryInitial
	for {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-s.advertWake:
				if !timer.Stop() {
					<-timer.C
				}
			case <-s.ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return
			}
		}
		s.mu.Lock()
		advertiser := s.advertiser
		s.mu.Unlock()
		if advertiser == nil {
			select {
			case <-s.advertWake:
				continue
			case <-s.ctx.Done():
				return
			}
		}
		_, err := s.RetryAdvertisements(s.ctx, advertiser)
		select {
		case <-s.advertWake:
		default:
		}
		if err != nil {
			delay = backoff
			backoff = min(backoff*2, advertRetryMaximum)
		} else {
			delay = advertRetryMaximum
			backoff = advertRetryInitial
		}
	}
}

func (s *Store) wakeAdvertRetry() {
	select {
	case s.advertWake <- struct{}{}:
	default:
	}
}

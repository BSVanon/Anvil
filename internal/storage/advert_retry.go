package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/syndtr/goleveldb/leveldb/util"
)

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

// WakeAdvertRetry asks the retry worker to check pending adverts immediately.
func (s *Store) WakeAdvertRetry() { s.wakeAdvertRetry() }

func (s *Store) wakeAdvertRetry() {
	select {
	case s.advertWake <- struct{}{}:
	default:
	}
}

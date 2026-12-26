package storage

import (
	"os"
)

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
	if renewal && !s.unlisted && pending.Outpoint == "" && (obj.AdvertOutpoint == "" || len(obj.AdvertBEEF) == 0) {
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

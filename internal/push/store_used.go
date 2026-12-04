package push

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"time"
)

// markUsed records a successful push. The time is kept in memory and written
// by Flush, so a push does not cost a synced file write.
func (s *Store) markUsed(sub *Subscription, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.subs[sub.Owner][sub.DeviceID]; e != nil && e.sub == sub {
		e.lastUsed, e.dirty = at.Unix(), true
	}
}

// Flush writes the last-used times recorded since the last flush.
func (s *Store) Flush() error { return s.FlushContext(context.Background()) }

// FlushContext is Flush, stopping when ctx ends. What it has not written is
// lost, which is harmless: a last-used time is only a display field.
func (s *Store) FlushContext(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var first error
	for _, devices := range s.subs {
		for _, e := range devices {
			if !e.dirty {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			rec := *e.sub
			rec.LastUsed = e.lastUsed
			raw, err := json.Marshal(&rec)
			if err == nil {
				err = writeAtomic(filepath.Join(s.dir, "subs", fileName(rec.Owner, rec.DeviceID)), raw)
			}
			if err != nil && first == nil {
				first = err
				continue
			}
			e.dirty = false
		}
	}
	return first
}

func sortDevices(devices []Device) {
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].CreatedAt != devices[j].CreatedAt {
			return devices[i].CreatedAt < devices[j].CreatedAt
		}
		return devices[i].DeviceID < devices[j].DeviceID
	})
}

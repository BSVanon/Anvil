package content

import (
	"container/list"
	"time"
)

const (
	// DefaultCacheMaxBytes is the in-memory content-cache budget used when
	// callers do not configure one explicitly.
	DefaultCacheMaxBytes int64 = 256 * 1024 * 1024

	// cacheEntryOverhead accounts for the cache map/list bookkeeping and the
	// entry object itself, in addition to its key, content type, and data.
	cacheEntryOverhead int64 = 256
	cacheMaxEntries          = 10_000
)

type cacheEntry struct {
	*inscription
	size  int64
	order *list.Element
}

// SetCacheMaxBytes changes the cache's byte budget. A zero budget keeps
// serving content but retains no entries. Configuration rejects negatives;
// treating one as zero here keeps this setter safe for direct callers.
func (s *Server) SetCacheMaxBytes(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	s.mu.Lock()
	s.cacheMaxBytes = maxBytes
	s.evictCacheLocked(time.Now())
	s.mu.Unlock()
}

// storeInscription caches insc under cacheKey. The cached Data is always a
// copy, so a small inscription cannot keep a decoded transaction buffer live.
// The caller always receives its original inscription, whether or not caching
// is permitted by the byte budget.
func (s *Server) storeInscription(cacheKey string, insc *inscription) {
	size := inscriptionCacheSize(cacheKey, insc)
	s.mu.Lock()
	if old := s.cache[cacheKey]; old != nil {
		s.removeCacheEntryLocked(cacheKey, old)
	}
	if s.cacheMaxBytes == 0 || size > s.cacheMaxBytes/16 {
		s.mu.Unlock()
		return
	}

	// Always copy: a slice can pin a larger buffer even when its cap equals
	// its len (one cut from the tail of a decoded transaction), and the cost
	// is bounded by the per-item ceiling above.
	stored := *insc
	stored.Data = make([]byte, len(insc.Data))
	copy(stored.Data, insc.Data)
	entry := &cacheEntry{inscription: &stored, size: size}
	entry.order = s.cacheOrder.PushBack(cacheKey)
	s.cache[cacheKey] = entry
	s.cacheBytes += size
	s.evictCacheLocked(time.Now())
	s.mu.Unlock()
}

func inscriptionCacheSize(cacheKey string, insc *inscription) int64 {
	return int64(len(insc.Data)) + int64(len(insc.ContentType)) + int64(len(cacheKey)) + cacheEntryOverhead
}

func (s *Server) evictCacheLocked(now time.Time) {
	for {
		front := s.cacheOrder.Front()
		if front == nil {
			return
		}
		key := front.Value.(string)
		entry := s.cache[key]
		if entry == nil || entry.order != front {
			// The order list and the map disagree. Drop the stale list
			// element so the loop always makes progress.
			s.cacheOrder.Remove(front)
			continue
		}
		if now.Sub(entry.FetchedAt) >= s.maxAge {
			s.removeCacheEntryLocked(key, entry)
			continue
		}
		if len(s.cache) <= cacheMaxEntries && s.cacheBytes <= s.cacheMaxBytes {
			return
		}
		s.removeCacheEntryLocked(key, entry)
	}
}

func (s *Server) removeCacheEntryLocked(key string, entry *cacheEntry) {
	if entry == nil {
		return
	}
	delete(s.cache, key)
	s.cacheOrder.Remove(entry.order)
	s.cacheBytes -= entry.size
}

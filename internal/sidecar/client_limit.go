package sidecar

import (
	"container/list"
	"net/http"
	"sync"
	"time"
)

// maxClientBuckets bounds the clients one entry tracks. At the bound the
// client unseen for longest is forgotten, so memory stays fixed however many
// clients arrive.
const maxClientBuckets = 4096

// RateLimited is the refusal of a forward over its entry's per-client limit.
func RateLimited() *Failure {
	return &Failure{http.StatusTooManyRequests, "ERR_SIDECAR_CLIENT_RATE", "Sidecar client rate limit exceeded."}
}

type clientBucket struct {
	key    string
	last   time.Time
	tokens float64
}

// entryClients is one entry's buckets, least recently seen at the back of the
// list, so a new client at the bound evicts in constant time.
type entryClients struct {
	revision string
	buckets  map[string]*list.Element // of *clientBucket
	recent   *list.List
}

// clientLimits holds each limited entry's per-client buckets. The key is the
// caller's BRC-31 identity or, for an auth=none entry, its client address
// key: it is only a map key, and nothing here logs or returns it.
//
// Eviction forgets a client, which then starts again with a full burst. It
// happens only after maxClientBuckets other clients have been seen since that
// client's last request, and takes the one idle longest, which is the one
// closest to a full bucket anyway. Filling the table therefore costs a
// spray of 4096 distinct identities or addresses inside the time one burst
// takes to refill, and a bucket that refills sooner than that loses nothing.
type clientLimits struct {
	mu      sync.Mutex
	entries map[string]*entryClients
}

// AllowClient takes one token for key from the entry's per-client bucket. An
// entry without client_rate_per_min is unlimited. A replaced entry starts
// with fresh buckets.
func (r *Registry) AllowClient(entry Entry, key string) bool {
	return r.clients.allow(entry, key, time.Now())
}

func (c *clientLimits) allow(entry Entry, key string, now time.Time) bool {
	if !entry.ClientLimited() {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*entryClients)
	}
	group := c.entries[entry.Name]
	if group == nil || group.revision != entry.revision {
		group = &entryClients{revision: entry.revision, buckets: make(map[string]*list.Element), recent: list.New()}
		c.entries[entry.Name] = group
	}
	burst := float64(entry.clientBurst())
	perSecond := float64(entry.ClientRatePerMin) / 60
	var bucket *clientBucket
	if element := group.buckets[key]; element != nil {
		bucket = element.Value.(*clientBucket)
		group.recent.MoveToFront(element)
		if now.After(bucket.last) {
			bucket.tokens = min(burst, bucket.tokens+now.Sub(bucket.last).Seconds()*perSecond)
			bucket.last = now
		}
	} else {
		if group.recent.Len() >= maxClientBuckets {
			oldest := group.recent.Back()
			delete(group.buckets, oldest.Value.(*clientBucket).key)
			group.recent.Remove(oldest)
		}
		bucket = &clientBucket{key: key, last: now, tokens: burst}
		group.buckets[key] = group.recent.PushFront(bucket)
	}
	if bucket.tokens < 1 {
		return false
	}
	bucket.tokens--
	return true
}

// retain drops the buckets of every entry that is gone from the registry or
// no longer has a client limit. The caller holds the registry lock, which is
// taken before this one everywhere.
func (c *clientLimits) retain(services map[string]*service) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name := range c.entries {
		if svc := services[name]; svc == nil || !svc.entry.ClientLimited() {
			delete(c.entries, name)
		}
	}
}

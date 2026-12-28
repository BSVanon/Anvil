package gateway

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"
)

const (
	siteConfigCacheSize    = 64
	siteConfigFetchMessage = "site config unavailable"
)

var siteConfigFetchError = errors.New(siteConfigFetchMessage)

type siteConfigCacheEntry struct {
	outpoint string
	config   EffectiveSiteConfig
}

type siteConfigFlight struct {
	ctx    context.Context
	done   chan struct{}
	config EffectiveSiteConfig
	err    error
}

// Only the result of evaluating immutable map data is shared. Site policy
// and request transport are applied separately for each response.
type siteConfigCache struct {
	content  contentFetcher
	timeout  time.Duration
	mu       sync.Mutex
	items    map[string]*list.Element
	lru      list.List
	inFlight map[string]*siteConfigFlight
}

func newSiteConfigCache(content contentFetcher) *siteConfigCache {
	return &siteConfigCache{
		content: content, timeout: scopeScanTimeout,
		items: make(map[string]*list.Element), inFlight: make(map[string]*siteConfigFlight),
	}
}

// lookupOrStart joins or starts one detached evaluation per map. A nil flight
// means the evaluation is already cached.
func (c *siteConfigCache) lookupOrStart(ctx context.Context, mapOutpoint string, byPath map[string]string) (EffectiveSiteConfig, *siteConfigFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element := c.items[mapOutpoint]; element != nil {
		c.lru.MoveToFront(element)
		return element.Value.(siteConfigCacheEntry).config, nil
	}
	if flight := c.inFlight[mapOutpoint]; flight != nil {
		return EffectiveSiteConfig{}, flight
	}
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.timeout)
	flight := &siteConfigFlight{ctx: fetchCtx, done: make(chan struct{})}
	c.inFlight[mapOutpoint] = flight
	go c.fetch(mapOutpoint, byPath, flight, cancel)
	return EffectiveSiteConfig{}, flight
}

// put stores a completed evaluation with c.mu held.
func (c *siteConfigCache) put(outpoint string, config EffectiveSiteConfig) {
	if c.lru.Len() >= siteConfigCacheSize {
		oldest := c.lru.Back()
		delete(c.items, oldest.Value.(siteConfigCacheEntry).outpoint)
		c.lru.Remove(oldest)
	}
	c.items[outpoint] = c.lru.PushFront(siteConfigCacheEntry{outpoint, config})
}

func (c *siteConfigCache) fetch(mapOutpoint string, byPath map[string]string, flight *siteConfigFlight, cancel context.CancelFunc) {
	var config EffectiveSiteConfig
	err := siteConfigFetchError
	if txid, vout, ok := splitOutpoint(byPath[siteConfigMapKey]); ok {
		if raw, _, fetchErr := c.content.Inscription(flight.ctx, txid, vout); fetchErr == nil {
			config = EvaluateSiteConfig(raw, byPath)
			err = nil
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil && flight.ctx.Err() == nil {
		c.put(mapOutpoint, config)
		flight.config = config
	} else {
		flight.err = siteConfigFetchError
	}
	delete(c.inFlight, mapOutpoint)
	close(flight.done)
	cancel()
}

func (c *siteConfigCache) load(ctx context.Context, mapOutpoint string, byPath map[string]string) (EffectiveSiteConfig, error) {
	cached, flight := c.lookupOrStart(ctx, mapOutpoint, byPath)
	if flight == nil {
		return cached, nil
	}
	select {
	case <-ctx.Done():
		return EffectiveSiteConfig{}, ctx.Err()
	case <-flight.ctx.Done():
		// A finished worker publishes before canceling. On deadline expiry,
		// release waiters even when the fetcher is still holding the flight.
		select {
		case <-flight.done:
			return flight.config, flight.err
		default:
			return EffectiveSiteConfig{}, siteConfigFetchError
		}
	}
}

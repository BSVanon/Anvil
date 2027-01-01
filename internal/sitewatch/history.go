package sitewatch

import (
	"context"
	"sync"

	"github.com/BSVanon/Anvil/internal/ordtrack"
)

type ReadWatchedLink func(context.Context, string, int) (ordtrack.WatchedLink, error)

type linkKey struct{ origin, outpoint string }

type pinnedLink struct {
	link ordtrack.WatchedLink
	refs int
}

type historySet struct {
	links   []ordtrack.WatchedLink
	content map[string]struct{}
}

type historyCache struct {
	mu     sync.Mutex
	pinned map[linkKey]pinnedLink
	sites  map[string]*historySet
	lru    factCache[linkKey, ordtrack.WatchedLink]
}

func (c *historyCache) lookup(key linkKey) (ordtrack.WatchedLink, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pinned[key]; ok {
		return p.link, true
	}
	return c.lru.get(key)
}

func (c *historyCache) remember(key linkKey, link ordtrack.WatchedLink) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, pinned := c.pinned[key]; !pinned {
		c.lru.put(key, link, 0)
	}
}

func (c *historyCache) pin(site string, set *historySet) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pinLocked(site, set)
}

func (c *historyCache) pinLocked(site string, set *historySet) {
	if prior := c.sites[site]; prior != nil {
		for _, link := range prior.links {
			key := linkKey{link.Origin, link.Outpoint}
			entry := c.pinned[key]
			entry.refs--
			if entry.refs == 0 {
				delete(c.pinned, key)
				c.lru.put(key, link, 0)
			} else {
				c.pinned[key] = entry
			}
		}
		delete(c.sites, site)
	}
	if set == nil {
		return
	}
	c.sites[site] = set
	for _, link := range set.links {
		key := linkKey{link.Origin, link.Outpoint}
		if e := c.lru.items[key]; e != nil {
			c.lru.remove(e)
		}
		c.pinned[key] = pinnedLink{link, c.pinned[key].refs + 1}
	}
}

func (c *historyCache) walk(ctx context.Context, origin string, id Identity, read ReadWatchedLink) *historySet {
	set := &historySet{content: make(map[string]struct{})}
	outpoint, seq := id.Tip, id.Seq
	for len(set.links) < versionHistorySize && ctx.Err() == nil {
		key := linkKey{origin, outpoint}
		link, hit := c.lookup(key)
		if !hit {
			var err error
			link, err = read(ctx, origin, seq)
			if err != nil || ctx.Err() != nil {
				return nil
			}
		}
		if !validHistoryLink(link, key, seq) || (seq == id.Seq && link.Content != id.Content) {
			return nil
		}
		if !hit {
			c.remember(key, link)
		}
		set.links = append(set.links, link)
		set.content[link.Content] = struct{}{}
		if seq == 0 || len(set.links) == versionHistorySize {
			return set
		}
		outpoint, seq = link.Prev, seq-1
	}
	return nil
}

func validHistoryLink(link ordtrack.WatchedLink, key linkKey, seq int) bool {
	if seq < 0 || key.outpoint == "" || link.Origin != key.origin || link.Outpoint != key.outpoint ||
		link.Seq != seq || link.Content == "" {
		return false
	}
	if seq == 0 {
		return link.Outpoint == key.origin && link.Prev == ""
	}
	return link.Prev != ""
}

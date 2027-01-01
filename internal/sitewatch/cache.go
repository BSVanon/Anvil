package sitewatch

import "container/list"

type cacheEntry[K comparable, V any] struct {
	key    K
	value  V
	weight int
}

// factCache is an LRU protected by the caller's lock.
type factCache[K comparable, V any] struct {
	items                      map[K]*list.Element
	order                      list.List
	limit, weightLimit, weight int
}

func (c *factCache[K, V]) get(key K) (value V, ok bool) {
	if e := c.items[key]; e != nil {
		c.order.MoveToFront(e)
		return e.Value.(cacheEntry[K, V]).value, true
	}
	return value, false
}

func (c *factCache[K, V]) remove(e *list.Element) {
	entry := e.Value.(cacheEntry[K, V])
	delete(c.items, entry.key)
	c.order.Remove(e)
	c.weight -= entry.weight
}

func (c *factCache[K, V]) put(key K, value V, weight int) {
	if c.items == nil {
		c.items = make(map[K]*list.Element)
	}
	if e := c.items[key]; e != nil {
		c.remove(e)
	}
	c.items[key] = c.order.PushFront(cacheEntry[K, V]{key, value, weight})
	c.weight += weight
	for c.order.Len() > c.limit || c.weight > c.weightLimit {
		c.remove(c.order.Back())
	}
}

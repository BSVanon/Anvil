package spendwatch

import (
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// remember caches a lookup's answer within the cache's bound.
func (w *Watcher) remember(key string, ans answer) {
	c := cached{ans: ans}
	if !ans.spent {
		c.expires = time.Now().Add(w.unspentTTL)
	} else if !ans.confirmed || ans.provider != txsource.WhatsOnChain {
		c.expires = time.Now().Add(w.unconfirmedTTL)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.cache[key]; !ok {
		w.cacheKeys = append(w.cacheKeys, key)
		for len(w.cacheKeys) > maxCached {
			delete(w.cache, w.cacheKeys[0])
			w.cacheKeys = w.cacheKeys[1:]
		}
	}
	w.cache[key] = c
}

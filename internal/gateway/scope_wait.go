package gateway

import (
	"context"
	"strings"
)

// scopeWithLimitsWait joins the same detached scan as InScope, returning
// false only when the caller's wait context ends before that scan does. The
// scan itself remains independent of the caller: its deadline is set inside
// the singleflight function below.
func (c *scopeCache) scopeWithLimitsWait(ctx context.Context, origin, latestOutpoint string, limits ScopeLimits) (*scopeResult, bool) {
	limits = normalizeScopeLimits(limits)
	key := scopeCacheKey(origin, latestOutpoint, limits)
	if cached := c.cacheGet(key); cached != nil {
		return cached, true
	}
	resultCh := c.sf.DoChan(key, func() (interface{}, error) {
		if cached := c.cacheGet(key); cached != nil {
			return cached, nil
		}

		scanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.scanTimeout)
		defer cancel()
		versions, rooted := c.versionRoots(origin, latestOutpoint)
		result := scanScope(scanCtx, c.content, origin, latestOutpoint, limits, scopeScanOptions{resolver: c.resolver, rootExpander: c.rootExpander}, versions...)
		if len(result.follows) > 0 {
			result.followsChecked = c.now()
		}
		if !result.complete || !rooted {
			result.expires = c.now().Add(c.retryTTL)
		}

		c.mu.Lock()
		prefix := origin + "|" + latestOutpoint + "|"
		for previous := range c.keyOf[origin] {
			if !strings.HasPrefix(previous, prefix) {
				c.removeKeyLocked(origin, previous)
			}
		}
		if _, replaced := c.byKey[key]; replaced {
			c.removeKeyLocked(origin, key)
		}
		if c.keyOf[origin] == nil {
			c.keyOf[origin] = make(map[string]struct{})
		}
		c.keyOf[origin][key] = struct{}{}
		c.byKey[key] = result
		_, warned := c.warned[key]
		_, counted := c.counted[key]
		truncated := len(result.truncatedBy) > 0
		logger, counters := c.logger, c.counters
		if truncated {
			if !warned {
				c.warned[key] = struct{}{}
			}
			if counters != nil && !counted {
				c.counted[key] = struct{}{}
			}
		}
		c.mu.Unlock()
		if truncated && !warned {
			logTruncation(logger, nil, origin, result)
		}
		if truncated && counters != nil && !counted {
			counters.ScopeTruncated.Add(1)
		}
		return result, nil
	})
	select {
	case value := <-resultCh:
		result, _ := value.Val.(*scopeResult)
		return result, true
	case <-ctx.Done():
		return nil, false
	}
}

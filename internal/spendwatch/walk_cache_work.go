package spendwatch

import (
	"context"
	"sync"

	"golang.org/x/sync/singleflight"
)

type walkCacheWorkKey struct{}

type walkCacheWork struct {
	sync.WaitGroup
}

// A canceled cache wait leaves the flight running. Register its completion
// before returning to the walk (or to an already tracked nested cache flight),
// so the walk can keep its slot until the detached work returns.
func trackDetachedCacheFlight(ctx context.Context, result <-chan singleflight.Result) {
	if pending, ok := ctx.Value(walkCacheWorkKey{}).(*walkCacheWork); ok {
		pending.Add(1)
		go func() {
			defer pending.Done()
			<-result
		}()
	}
}

package txrelay

import (
	"context"
	"time"
)

// attemptContext gives one endpoint no more than its request limit while
// reserving enough of the walk for every later eligible endpoint.
func (c *ARCClient) attemptContext(ctx context.Context, indices []int, position int) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithTimeout(ctx, c.opts.RequestTimeout)
	}
	left := time.Until(deadline)
	if left <= 0 {
		return context.WithCancel(ctx)
	}

	reserve := time.Duration(0)
	for _, index := range indices[position+1:] {
		switch c.endpoints[index].Kind {
		case BroadcasterARC, BroadcasterBSVBroadcaster:
			reserve += broadcasterARCReserve
		default:
			reserve += broadcasterSubmitReserve
		}
	}

	budget := left - reserve
	floor := min(broadcasterAttemptFloor, left)
	if budget < floor {
		budget = floor
	}
	if budget > c.opts.RequestTimeout {
		budget = c.opts.RequestTimeout
	}
	if budget > left {
		budget = left
	}
	return context.WithTimeout(ctx, budget)
}

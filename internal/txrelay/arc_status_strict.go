package txrelay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// ErrStatusNotFound is QueryStatusStrictContext's positive not-found: every
// status-capable endpoint was asked and each answered HTTP 404.
var ErrStatusNotFound = errors.New("no status endpoint knows the transaction")

// statusWalk is the outcome of one walk over the status-capable endpoints.
type statusWalk struct {
	response *ARCResponse  // the first valid HTTP 200, or nil
	err      error         // the walk error QueryStatusContext returns
	failures []walkFailure // one per endpoint asked without a valid answer
	complete bool          // the walk asked every endpoint it chose
}

// QueryStatusStrictContext is QueryStatusContext for a caller that must tell
// a positive not-found from a fault. It walks the same endpoints the same way
// and returns the first valid HTTP 200, whatever its txStatus: a REJECTED or
// UNKNOWN record is one endpoint's verdict, never absence, and the caller
// classifies it (the wallet's services count it as unsettled). It returns
// ErrStatusNotFound only when this walk asked every configured status-capable
// endpoint (none was skipped while cooling down, and the walk was not cut
// short) and each answered HTTP 404. Every other failure is
// QueryStatusContext's ordinary error.
func (c *ARCClient) QueryStatusStrictContext(ctx context.Context, txid string) (*ARCResponse, error) {
	walk := c.walkStatus(ctx, txid)
	if walk.response != nil {
		return walk.response, nil
	}
	if walk.complete && len(walk.failures) == c.statusEndpointCount() && allHTTPNotFound(walk.failures) {
		return nil, ErrStatusNotFound
	}
	return nil, walk.err
}

func allHTTPNotFound(failures []walkFailure) bool {
	if len(failures) == 0 {
		return false
	}
	for _, failure := range failures {
		if failure.httpStatus != http.StatusNotFound {
			return false
		}
	}
	return true
}

// statusEndpointCount is the number of configured endpoints that answer
// status queries. The endpoint list is fixed when the client is built.
func (c *ARCClient) statusEndpointCount() int {
	count := 0
	for _, endpoint := range c.endpoints {
		if endpoint.Kind == BroadcasterARC || endpoint.Kind == BroadcasterBSVBroadcaster {
			count++
		}
	}
	return count
}

// walkStatus walks the lifecycle-capable endpoints while honoring ctx. A
// context without a deadline is bounded by the configured timeout. The first
// HTTP 200 with a valid response wins; every other result advances to the
// next endpoint.
func (c *ARCClient) walkStatus(ctx context.Context, txid string) statusWalk {
	canonicalTxID, err := normalizeTxID(txid)
	if err != nil {
		return statusWalk{err: fmt.Errorf("invalid status query txid: %w", err)}
	}
	ctx, cancel := c.boundWalk(ctx)
	defer cancel()

	indices := c.walkIndices(true)
	if len(indices) == 0 {
		return statusWalk{err: errors.New("no arc or bsv-broadcaster endpoint is configured for status queries")}
	}
	var failures []walkFailure
	for position, index := range indices {
		if err := ctx.Err(); err != nil {
			return statusWalk{err: joinWalkContext(failures, err), failures: failures}
		}
		endpoint := c.endpoints[index]
		started := time.Now()
		attemptCtx, attemptCancel := c.attemptContext(ctx, indices, position)
		result := c.queryEndpoint(attemptCtx, endpoint, canonicalTxID)
		attemptCancel()
		if result.response != nil {
			return statusWalk{response: result.response}
		}
		cooldownReason := result.cooldownReason
		if ctx.Err() != nil {
			cooldownReason = ""
			if time.Since(started) >= broadcasterContextGrace {
				cooldownReason = "status context ended after a long attempt"
			}
		}
		if cooldownReason != "" {
			c.startCooldown(index, endpoint, cooldownReason)
		}
		failures = append(failures, walkFailure{
			host: endpointHost(endpoint), reason: result.reason, err: result.err, httpStatus: result.httpStatus,
		})
		if ctx.Err() != nil {
			return statusWalk{err: joinWalkContext(failures, ctx.Err()), failures: failures}
		}
	}
	return statusWalk{err: joinWalkFailures(failures), failures: failures, complete: true}
}

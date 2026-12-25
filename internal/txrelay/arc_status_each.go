package txrelay

import (
	"context"
	"net/http"
)

// EndpointStatus is one status-capable endpoint's answer about a txid, read
// leniently (ReadStatusReply). Mined: its reply, at any HTTP status, is
// not about another txid and indicates mined in any form. Clean: an HTTP 200
// reply that is clean (StatusReply.BroadcasterClean). Neither set means that
// endpoint gave no answer: an error, a timeout, an HTTP 404 or any other
// non-200 status, a malformed or mismatched reply, or a status that is
// UNKNOWN, blank, null, missing or not recognized.
type EndpointStatus struct {
	Mined bool
	Clean bool
}

// SetStatusObserver supplies a function that sees every status query's
// reply on this client, the walk's included, with the queried txid: each
// reply that arrived, at any HTTP status. It only observes; no query's
// result changes. Set it once, before any request; only offline recovery's
// status check sets it.
func (c *ARCClient) SetStatusObserver(observe func(txid string, body []byte)) {
	if c != nil {
		c.statusObserver = observe
	}
}

// QueryStatusEachContext asks every status-capable endpoint (kinds arc and
// bsv-broadcaster) about txid, one request each, through the same
// per-endpoint status request as the walk (statusRequest), and returns every
// answer, one per endpoint. Unlike the walk, a 200 from one endpoint does
// not stop the others, and an endpoint cooling down is still asked. It
// starts no cool-down. A client with no status-capable endpoint returns no
// answers. Only offline recovery's status check calls it.
//
// A broadcaster answers 404 for any transaction it was never given, so a 404
// is no answer here. Every endpoint shares the one walk budget: one that
// times out is no answer, and the endpoints after it get only what remains.
func (c *ARCClient) QueryStatusEachContext(ctx context.Context, txid string) []EndpointStatus {
	if c == nil || c.statusEndpointCount() == 0 {
		return nil
	}
	canonical, err := normalizeTxID(txid)
	if err != nil {
		return []EndpointStatus{{}}
	}
	ctx, cancel := c.boundWalk(ctx)
	defer cancel()
	indices := make([]int, 0, len(c.endpoints))
	for i, endpoint := range c.endpoints {
		if endpoint.Kind == BroadcasterARC || endpoint.Kind == BroadcasterBSVBroadcaster {
			indices = append(indices, i)
		}
	}
	answers := make([]EndpointStatus, 0, len(indices))
	for position, index := range indices {
		if ctx.Err() != nil {
			answers = append(answers, EndpointStatus{})
			continue
		}
		endpoint := c.endpoints[index]
		attemptCtx, attemptCancel := c.attemptContext(ctx, indices, position)
		result := c.statusRequest(attemptCtx, endpoint, canonical)
		attemptCancel()
		if result.err != nil {
			answers = append(answers, EndpointStatus{})
			continue
		}
		reply := ReadStatusReply(result.body, canonical)
		answers = append(answers, EndpointStatus{
			Mined: reply.Mined,
			Clean: result.status == http.StatusOK && reply.BroadcasterClean(endpoint.Kind),
		})
	}
	return answers
}

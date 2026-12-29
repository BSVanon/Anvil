package main

import (
	"context"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// gaspPeerRequestLimiter shares one token bucket per remote authority across
// every topic and GASP run in this process. A zero rate deliberately has no
// bucket, for operators that need the former unrestricted behaviour.
type gaspPeerRequestLimiter struct {
	rate  float64
	burst float64

	mu      sync.Mutex
	buckets map[string]*gaspPeerRequestBucket
}

type gaspPeerRequestBucket struct {
	tokens float64
	last   time.Time
}

func newGASPPeerRequestLimiter(rate float64) *gaspPeerRequestLimiter {
	if rate <= 0 {
		return nil
	}
	return &gaspPeerRequestLimiter{
		rate: rate, burst: math.Max(1, math.Ceil(rate)), buckets: make(map[string]*gaspPeerRequestBucket),
	}
}

func (l *gaspPeerRequestLimiter) wait(ctx context.Context, endpoint string) error {
	if l == nil || l.rate <= 0 {
		return nil
	}
	host := gaspRemoteHost(endpoint)
	for {
		now := time.Now()
		l.mu.Lock()
		bucket := l.buckets[host]
		if bucket == nil {
			bucket = &gaspPeerRequestBucket{tokens: l.burst, last: now}
			l.buckets[host] = bucket
		}
		bucket.tokens = math.Min(l.burst, bucket.tokens+now.Sub(bucket.last).Seconds()*l.rate)
		bucket.last = now
		if bucket.tokens >= 1 {
			bucket.tokens--
			l.mu.Unlock()
			return nil
		}
		wait := time.Duration((1 - bucket.tokens) / l.rate * float64(time.Second))
		l.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func gaspRemoteHost(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err == nil && parsed.Host != "" {
		return strings.ToLower(parsed.Host)
	}
	return strings.ToLower(endpoint)
}

// gaspLogPeer uses only the dialed authority. The rate limiter's fallback
// key may be an entire endpoint and is unsuitable for a log record.
func gaspLogPeer(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Hostname() == "" {
		return ""
	}
	return gaspRemoteHost(endpoint)
}

type gaspPeerRateRemote struct {
	gasp.Remote
	endpoint string
	limiter  *gaspPeerRequestLimiter
}

func newGASPPeerRateRemote(remote gasp.Remote, endpoint string, limiter *gaspPeerRequestLimiter) *gaspPeerRateRemote {
	return &gaspPeerRateRemote{Remote: remote, endpoint: endpoint, limiter: limiter}
}

func (r *gaspPeerRateRemote) GetInitialResponse(ctx context.Context, request *gasp.InitialRequest) (*gasp.InitialResponse, error) {
	if err := r.limiter.wait(ctx, r.endpoint); err != nil {
		return nil, err
	}
	return r.Remote.GetInitialResponse(ctx, request)
}

func (r *gaspPeerRateRemote) GetInitialReply(ctx context.Context, response *gasp.InitialResponse) (*gasp.InitialReply, error) {
	if err := r.limiter.wait(ctx, r.endpoint); err != nil {
		return nil, err
	}
	return r.Remote.GetInitialReply(ctx, response)
}

func (r *gaspPeerRateRemote) SubmitNode(ctx context.Context, node *gasp.Node) (*gasp.NodeResponse, error) {
	if err := r.limiter.wait(ctx, r.endpoint); err != nil {
		return nil, err
	}
	return r.Remote.SubmitNode(ctx, node)
}

func (r *gaspPeerRateRemote) RequestNode(ctx context.Context, graphID, outpoint *transaction.Outpoint, metadata bool) (*gasp.Node, error) {
	if err := r.limiter.wait(ctx, r.endpoint); err != nil {
		return nil, err
	}
	return r.Remote.RequestNode(ctx, graphID, outpoint, metadata)
}

type gaspPeerRequestLimiterKey struct{}

func withGASPPeerRequestLimiter(ctx context.Context, limiter *gaspPeerRequestLimiter) context.Context {
	return context.WithValue(ctx, gaspPeerRequestLimiterKey{}, limiter)
}

func gaspPeerRequestLimiterFrom(ctx context.Context) *gaspPeerRequestLimiter {
	limiter, _ := ctx.Value(gaspPeerRequestLimiterKey{}).(*gaspPeerRequestLimiter)
	return limiter
}

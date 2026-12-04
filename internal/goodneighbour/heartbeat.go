package goodneighbour

import (
	"context"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

const maxTipAge = 2 * time.Hour

// HeadersHealthy evaluates synchronization rather than ordinary block age.
// A slow block does not make a node unhealthy if its last successful sync was
// recent and its tip matched the source.
func HeadersHealthy(lastSuccess time.Time, tipMatched bool, tipTime time.Time, now time.Time, freshness time.Duration) bool {
	if lastSuccess.IsZero() || now.Sub(lastSuccess) > freshness || !tipMatched {
		return false
	}
	return tipTime.IsZero() || now.Sub(tipTime) <= maxTipAge
}

// Heartbeat calls configured monitor endpoints without ever logging them.
// Its client is a netguard Trusted client, including when proxy mode is all.
type Heartbeat struct {
	PingURL  string
	FailURL  string
	Interval time.Duration
	Healthy  func() bool
	Client   *http.Client
}

func (h Heartbeat) client() *http.Client {
	if h.Client != nil {
		return h.Client
	}
	return netguard.TrustedClient(netguard.TimeoutOptions(30 * time.Second))
}

// Run performs a check immediately and after each interval until ctx ends.
func (h Heartbeat) Run(ctx context.Context) {
	if h.Interval <= 0 {
		h.Interval = 10 * time.Minute
	}
	tick := time.NewTicker(h.Interval)
	defer tick.Stop()
	failed := false
	for {
		if h.Healthy == nil || h.Healthy() {
			failed = false
			h.request(ctx, h.PingURL)
		} else if !failed {
			failed = true
			h.request(ctx, h.FailURL)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (h Heartbeat) request(ctx context.Context, url string) {
	if url == "" {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return
	}
	resp, err := h.client().Do(req)
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}

package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/feeds"
	"github.com/BSVanon/Anvil/internal/netguard"
)

const (
	apiURLCheckTimeout  = 5 * time.Second
	apiURLCheckInterval = 30 * time.Minute
	apiURLCheckMaxBody  = 64 << 10
)

var apiURLRetryIntervals = [...]time.Duration{
	15 * time.Second,
	30 * time.Second,
	time.Minute,
	2 * time.Minute,
	5 * time.Minute,
}

// heartbeatAPIURL decides what api_url the heartbeat carries. It returns the
// configured node.public_url only when the url is a clean https url, the node
// publishes topology (checked at call time), and a self-check passed: the
// url's own /status answered 200 with this node's identity_key.
type heartbeatAPIURL struct {
	url             string // normalized; "" when node.public_url is not acceptable
	identity        string
	publishTopology func() bool
	client          *http.Client
	logf            func(format string, args ...any)
	waitFor         func(context.Context, time.Duration) bool

	mu       sync.Mutex
	verified bool
	known    bool // a check has completed at least once
	retries  int  // consecutive failed checks already scheduled
}

// newHeartbeatAPIURL builds the checker. base supplies the transport (nil uses
// netguard.TrustedClient); redirects are never followed and each request is time-limited.
func newHeartbeatAPIURL(publicURL, identity string, publishTopology func() bool, base *http.Client) *heartbeatAPIURL {
	normalized, _ := feeds.NormalizeAPIURL(strings.TrimSpace(publicURL))
	var client *http.Client
	if base != nil {
		copied := *base
		client = &copied
	} else {
		// node.public_url is operator configuration, so the check uses the
		// trusted-endpoint client on the process-wide network guard.
		client = netguard.TrustedClient(netguard.Options{Timeout: apiURLCheckTimeout})
	}
	client.Timeout = apiURLCheckTimeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &heartbeatAPIURL{
		url: normalized, identity: strings.ToLower(identity), publishTopology: publishTopology,
		client: client, logf: log.Printf, waitFor: waitForAPIURLCheck,
	}
}

// Fn is the HeartbeatSources.APIURLFn value.
func (h *heartbeatAPIURL) Fn() func() string {
	return func() string {
		if h.url == "" || h.identity == "" || h.publishTopology == nil || !h.publishTopology() {
			return ""
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if !h.verified {
			return ""
		}
		return h.url
	}
}

// Start runs the self-check now and then at the appropriate interval, off the
// caller's goroutine. tick is replaceable in tests; nil uses timed checks. The
// returned channel closes when the checker stops.
func (h *heartbeatAPIURL) Start(ctx context.Context, tick <-chan time.Time) <-chan struct{} {
	done := make(chan struct{})
	if h.url == "" {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		h.Check(ctx)
		for {
			if tick == nil {
				if !h.waitFor(ctx, h.nextCheckInterval()) {
					return
				}
			} else {
				select {
				case <-ctx.Done():
					return
				case <-tick:
				}
			}
			h.Check(ctx)
		}
	}()
	return done
}

func waitForAPIURLCheck(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (h *heartbeatAPIURL) nextCheckInterval() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.verified {
		return apiURLCheckInterval
	}
	interval := apiURLRetryIntervals[min(h.retries, len(apiURLRetryIntervals)-1)]
	h.retries++
	return interval
}

// Check runs one self-check and records the result, logging only a change.
func (h *heartbeatAPIURL) Check(ctx context.Context) {
	ok := h.selfCheck(ctx)
	h.mu.Lock()
	changed := !h.known || h.verified != ok
	h.known, h.verified = true, ok
	if ok {
		h.retries = 0
	}
	h.mu.Unlock()
	if !changed {
		return
	}
	if ok {
		h.logf("heartbeat api_url: self-check passed, publishing configured URL")
	} else {
		h.logf("heartbeat api_url: self-check failed, not publishing configured URL")
	}
}

func (h *heartbeatAPIURL) selfCheck(ctx context.Context) bool {
	if h.url == "" || h.identity == "" {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.url+"/status", nil)
	if err != nil {
		return false
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, apiURLCheckMaxBody+1))
	if err != nil || len(body) > apiURLCheckMaxBody {
		return false
	}
	var status struct {
		IdentityKey string `json:"identity_key"`
	}
	if json.Unmarshal(body, &status) != nil {
		return false
	}
	return strings.ToLower(status.IdentityKey) == h.identity
}

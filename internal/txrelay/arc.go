package txrelay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

const (
	BroadcasterARC            = "arc"
	BroadcasterBSVBroadcaster = "bsv-broadcaster"
	BroadcasterWhatsOnChain   = "whatsonchain"
	BroadcasterBitails        = "bitails"
	BroadcasterBananaBlocks   = "bananablocks"
)

// BroadcasterEndpoint is one ordered transaction broadcast destination.
// URL is already defaulted and validated by internal/config in normal use.
type BroadcasterEndpoint struct {
	Kind   string `toml:"kind"`
	URL    string `toml:"url"`
	APIKey string `toml:"api_key"`
}

// Options is the restart-time broadcaster policy. Zero fields use the
// historical values so direct callers retain their prior behavior.
type Options struct {
	RequestTimeout, WalkTimeout, Cooldown time.Duration
	CooldownSet                           bool
}

func (o Options) normalized() Options {
	if o.RequestTimeout <= 0 {
		o.RequestTimeout = 30 * time.Second
	}
	if o.WalkTimeout <= 0 {
		o.WalkTimeout = 60 * time.Second
	}
	if !o.CooldownSet || o.Cooldown < 0 {
		o.Cooldown = 60 * time.Second
	}
	return o
}

// ARCResponse is the common answer presented to existing Anvil callers.
type ARCResponse struct {
	TxID         string `json:"txid"`
	Status       string `json:"txStatus"`
	BlockHash    string `json:"blockHash,omitempty"`
	BlockHeight  uint32 `json:"blockHeight,omitempty"`
	MerklePath   string `json:"merklePath,omitempty"`
	AlreadyKnown bool   `json:"alreadyKnown,omitempty"`
}

// Durations are variables so focused tests can shorten waits and cooldowns.
var (
	broadcasterAttemptFloor  = 2 * time.Second
	broadcasterARCReserve    = 6 * time.Second
	broadcasterSubmitReserve = 2 * time.Second
	broadcasterContextGrace  = 5 * time.Second
	bsvPollInterval          = 500 * time.Millisecond
	bsvPollWindow            = 5 * time.Second
)

// ARCClient walks an ordered list of transaction broadcasters. Cooldowns are
// shared by submissions and status queries and protected for concurrent use.
type ARCClient struct {
	endpoints  []BroadcasterEndpoint
	client     *http.Client
	logger     *slog.Logger
	redactor   *strings.Replacer
	statusInfo StatusInfoFetcher
	probes     *statusProbeCoordinator
	opts       Options

	cooldownMu sync.Mutex
	cooldowns  map[int]time.Time
}

// NewARCClient preserves the original single-ARC constructor.
func NewARCClient(baseURL, apiKey string) *ARCClient {
	return NewARCClientFromBroadcasters([]BroadcasterEndpoint{{
		Kind: BroadcasterARC, URL: baseURL, APIKey: apiKey,
	}})
}

// NewARCClientFromBroadcasters constructs a client from the effective config
// list. The slice is copied so callers cannot change a live walk.
func NewARCClientFromBroadcasters(endpoints []BroadcasterEndpoint) *ARCClient {
	return NewARCClientFromBroadcastersWithOptions(endpoints, Options{})
}

// newARCHTTPClient is the broadcaster walk's client: a netguard Trusted
// client (broadcasters are operator-configured) that never follows a
// redirect. The operator's request timeout also bounds the header wait.
func newARCHTTPClient(timeout time.Duration) *http.Client {
	client := netguard.TrustedClient(netguard.TimeoutOptions(timeout))
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client
}

func NewARCClientFromBroadcastersWithOptions(endpoints []BroadcasterEndpoint, opts Options) *ARCClient {
	opts = opts.normalized()
	copyOf := append([]BroadcasterEndpoint(nil), endpoints...)
	for i := range copyOf {
		copyOf[i].URL = strings.TrimRight(copyOf[i].URL, "/")
	}
	return &ARCClient{
		endpoints: copyOf,
		redactor:  newRemoteTextRedactor(copyOf),
		client:    newARCHTTPClient(opts.RequestTimeout),
		logger:    slog.Default(),
		cooldowns: make(map[int]time.Time),
		probes:    newStatusProbeCoordinator(),
		opts:      opts,
	}
}

// SetFailover preserves the legacy API by appending another ARC endpoint.
func (c *ARCClient) SetFailover(rawURL, apiKey string) {
	c.endpoints = append(c.endpoints, BroadcasterEndpoint{
		Kind: BroadcasterARC, URL: strings.TrimRight(rawURL, "/"), APIKey: apiKey,
	})
	c.redactor = newRemoteTextRedactor(c.endpoints)
}

// EndpointSummary returns kinds and hosts only, suitable for startup output.
func (c *ARCClient) EndpointSummary() string {
	parts := make([]string, 0, len(c.endpoints))
	for _, endpoint := range c.endpoints {
		parts = append(parts, endpoint.Kind+"="+endpointHost(endpoint))
	}
	return strings.Join(parts, ", ")
}

// Submit sends raw or Extended Format transaction bytes through the list.
func (c *ARCClient) Submit(raw []byte) (*ARCResponse, error) {
	return c.SubmitContext(context.Background(), raw)
}

// SubmitContext walks endpoints in order and stops on an answer, a conclusive
// ARC refusal, or the caller's context. A context without a deadline is
// bounded across the whole walk at its configured timeout.
func (c *ARCClient) SubmitContext(ctx context.Context, raw []byte) (*ARCResponse, error) {
	return c.submitContext(ctx, raw, SubmitOptions{})
}

func (c *ARCClient) submitContext(ctx context.Context, raw []byte, options SubmitOptions) (*ARCResponse, error) {
	ctx, cancel := c.boundWalk(ctx)
	defer cancel()

	input := makeSubmitInput(raw)
	input.resolveDuplicates = options.ResolveDuplicates
	if input.parseErr != nil {
		return nil, fmt.Errorf("broadcaster submit rejected locally: %w", input.parseErr)
	}
	indices := c.walkIndices(false)
	if len(indices) == 0 {
		return nil, errors.New("no transaction broadcasters configured")
	}

	var failures []walkFailure
	var bestBound *ARCResponse
	for position, index := range indices {
		if err := ctx.Err(); err != nil {
			return boundWalkAnswer(bestBound, joinWalkContext(failures, err))
		}

		endpoint := c.endpoints[index]
		started := time.Now()
		attemptCtx, attemptCancel := c.attemptContext(ctx, indices, position)
		result := c.submitEndpoint(attemptCtx, endpoint, input)
		attemptCancel()
		if result.boundResponse != nil && (bestBound == nil || laterARCStatus(result.boundResponse.Status, bestBound.Status)) {
			bestBound = result.boundResponse
		}
		if result.response != nil {
			if options.ResolveDuplicates {
				if result.response.Status == "MINED" {
					result.response.AlreadyKnown = true
				}
				if shouldProbeResponse(result.response) {
					if resolved := resolvedBroadcastResponse(result.response, c.resolveDuplicate(ctx, input.txid)); resolved != nil {
						return resolved, nil
					}
				}
			}
			return result.response, nil
		}
		if result.err == nil {
			result.err = errors.New("broadcaster returned no answer")
		}

		cooldownReason := result.cooldownReason
		if ctx.Err() != nil {
			cooldownReason = ""
			if time.Since(started) >= broadcasterContextGrace {
				cooldownReason = "caller context ended after a long attempt"
			}
		}
		if cooldownReason != "" {
			c.startCooldown(index, endpoint, cooldownReason)
		}

		failures = append(failures, walkFailure{
			host: endpointHost(endpoint), reason: result.reason, err: result.err,
		})
		if result.duplicate {
			original := joinWalkFailures(failures)
			if options.ResolveDuplicates {
				if resolved := resolvedBroadcastResponse(bestBound, c.resolveDuplicate(ctx, input.txid)); resolved != nil {
					return resolved, nil
				}
			}
			return boundWalkAnswer(bestBound, original)
		}
		var httpErr *ARCHTTPError
		if (endpoint.Kind == BroadcasterARC || endpoint.Kind == BroadcasterBSVBroadcaster) &&
			errors.As(result.err, &httpErr) && httpErr.Refused() {
			original := joinWalkFailures(failures)
			if options.ResolveDuplicates {
				if resolved := resolvedBroadcastResponse(bestBound, c.resolveDuplicate(ctx, input.txid)); resolved != nil {
					return resolved, nil
				}
			}
			return boundWalkAnswer(bestBound, original)
		}
		if ctx.Err() != nil {
			return boundWalkAnswer(bestBound, joinWalkContext(failures, ctx.Err()))
		}
	}
	original := joinWalkFailures(failures)
	if options.ResolveDuplicates {
		if resolved := resolvedBroadcastResponse(bestBound, c.resolveDuplicate(ctx, input.txid)); resolved != nil {
			return resolved, nil
		}
	}
	return boundWalkAnswer(bestBound, original)
}

// QueryStatus walks only lifecycle-capable endpoints. The first HTTP 200 with
// a valid response wins; every other result advances to the next endpoint.
func (c *ARCClient) QueryStatus(txid string) (*ARCResponse, error) {
	return c.QueryStatusContext(context.Background(), txid)
}

// QueryStatusContext walks lifecycle-capable endpoints while honoring ctx.
// A context without a deadline is bounded by its configured timeout.
func (c *ARCClient) QueryStatusContext(ctx context.Context, txid string) (*ARCResponse, error) {
	canonicalTxID, err := normalizeTxID(txid)
	if err != nil {
		return nil, fmt.Errorf("invalid status query txid: %w", err)
	}
	ctx, cancel := c.boundWalk(ctx)
	defer cancel()

	indices := c.walkIndices(true)
	if len(indices) == 0 {
		return nil, errors.New("no arc or bsv-broadcaster endpoint is configured for status queries")
	}
	var failures []walkFailure
	for position, index := range indices {
		if err := ctx.Err(); err != nil {
			return nil, joinWalkContext(failures, err)
		}
		endpoint := c.endpoints[index]
		started := time.Now()
		attemptCtx, attemptCancel := c.attemptContext(ctx, indices, position)
		result := c.queryEndpoint(attemptCtx, endpoint, canonicalTxID)
		attemptCancel()
		if result.response != nil {
			return result.response, nil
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
			host: endpointHost(endpoint), reason: result.reason, err: result.err,
		})
		if ctx.Err() != nil {
			return nil, joinWalkContext(failures, ctx.Err())
		}
	}
	return nil, joinWalkFailures(failures)
}

func (c *ARCClient) submitEndpoint(ctx context.Context, endpoint BroadcasterEndpoint, input submitInput) attemptResult {
	switch endpoint.Kind {
	case BroadcasterARC:
		return c.submitARC(ctx, endpoint, input)
	case BroadcasterBSVBroadcaster:
		return c.submitBSVBroadcaster(ctx, endpoint, input)
	case BroadcasterWhatsOnChain, BroadcasterBitails, BroadcasterBananaBlocks:
		return c.submitTxIDService(ctx, endpoint, input)
	default:
		return failedAttempt(fmt.Errorf("unknown broadcaster kind %q", endpoint.Kind), "unknown kind")
	}
}

func (c *ARCClient) queryEndpoint(ctx context.Context, endpoint BroadcasterEndpoint, txid string) attemptResult {
	switch endpoint.Kind {
	case BroadcasterARC:
		return c.queryARC(ctx, endpoint, txid)
	case BroadcasterBSVBroadcaster:
		return c.queryBSVBroadcaster(ctx, endpoint, txid)
	default:
		return failedAttempt(errors.New("broadcaster has no status endpoint"), "status unsupported")
	}
}

func (c *ARCClient) walkIndices(statusOnly bool) []int {
	now := time.Now()
	eligible := make([]int, 0, len(c.endpoints))
	ready := make([]int, 0, len(c.endpoints))
	c.cooldownMu.Lock()
	defer c.cooldownMu.Unlock()
	for i, endpoint := range c.endpoints {
		if statusOnly && endpoint.Kind != BroadcasterARC && endpoint.Kind != BroadcasterBSVBroadcaster {
			continue
		}
		eligible = append(eligible, i)
		if !c.cooldowns[i].After(now) {
			ready = append(ready, i)
		}
	}
	if len(ready) == 0 {
		return eligible
	}
	return ready
}

func (c *ARCClient) startCooldown(index int, endpoint BroadcasterEndpoint, reason string) {
	now := time.Now()
	c.cooldownMu.Lock()
	alreadyCooling := c.cooldowns[index].After(now)
	c.cooldowns[index] = now.Add(c.opts.Cooldown)
	c.cooldownMu.Unlock()
	if !alreadyCooling {
		c.logger.Warn("broadcaster cooling down", "host", endpointHost(endpoint), "reason", reason)
	}
}

func (c *ARCClient) boundWalk(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, c.opts.WalkTimeout)
}

func endpointHost(endpoint BroadcasterEndpoint) string {
	u, err := url.Parse(endpoint.URL)
	if err != nil || u.Host == "" {
		return "invalid-host"
	}
	return u.Host
}

package txsource

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Provider names, as used in [providers].order and reported as a
// FetchRawTx/FetchProof result's source.
const (
	WhatsOnChain = "whatsonchain"
	BananaBlocks = "bananablocks"
	Bitails      = "bitails"
)

// DefaultOrder is the order Anvil tries providers in when [providers].
// order is unset: WhatsOnChain (already integrated elsewhere in this
// codebase, the most complete), then BananaBlocks, then Bitails.
var DefaultOrder = []string{WhatsOnChain, BananaBlocks, Bitails}

// URLOverrides optionally replaces a provider's default base URL — for
// tests, and for an operator self-hosting a compatible mirror. An empty
// field keeps that provider's public default.
type URLOverrides struct {
	WhatsOnChain string
	BananaBlocks string
	Bitails      string
}

// endpoint is one provider's fixed shape: its default base URL and how to
// build its two paths from a (possibly overridden) base and a txid.
type endpoint struct {
	name        string
	defaultBase string
	rawPath     func(base, txid string) string
	proofPath   func(base, txid string) string
	// proofIsArray reports whether this provider's proof endpoint wraps its
	// single TSC-shaped object in a one-element JSON array (WhatsOnChain,
	// matching the array shape internal/spv already parsed before this
	// package existed) or returns the object directly (BananaBlocks,
	// Bitails) — confirmed against each provider's live API; see
	// testdata/ for the saved fixtures.
	proofIsArray bool
	// spentPath builds this provider's spent-output status URL from a
	// (possibly overridden) base, a txid and a vout — used only by
	// SpentStatus (spent.go).
	spentPath func(base, txid string, vout uint32) string
	// namesSpend reports whether this provider's spent-status reply can
	// ever name a spending transaction (see CanNameSpend).
	namesSpend bool
}

var endpoints = map[string]endpoint{
	WhatsOnChain: {
		name:        WhatsOnChain,
		defaultBase: "https://api.whatsonchain.com/v1/bsv/main",
		rawPath:     func(base, txid string) string { return base + "/tx/" + txid + "/hex" },
		proofPath:   func(base, txid string) string { return base + "/tx/" + txid + "/proof/tsc" },
		spentPath: func(base, txid string, vout uint32) string {
			return base + "/tx/" + txid + "/" + strconv.FormatUint(uint64(vout), 10) + "/spent"
		},
		proofIsArray: true,
		namesSpend:   true,
	},
	BananaBlocks: {
		name:        BananaBlocks,
		defaultBase: "https://bananablocks.com/api/v1",
		rawPath:     func(base, txid string) string { return base + "/tx/" + txid + "/hex" },
		proofPath:   func(base, txid string) string { return base + "/tx/" + txid + "/proof" },
		spentPath: func(base, txid string, vout uint32) string {
			return base + "/txo/" + txid + "/" + strconv.FormatUint(uint64(vout), 10) + "/spend"
		},
		proofIsArray: false,
		namesSpend:   true,
	},
	Bitails: {
		name:        Bitails,
		defaultBase: "https://api.bitails.io",
		rawPath:     func(base, txid string) string { return base + "/download/tx/" + txid + "/hex" },
		proofPath:   func(base, txid string) string { return base + "/tx/" + txid + "/proof/tsc" },
		spentPath: func(base, txid string, vout uint32) string {
			return base + "/tx/" + txid + "/output/" + strconv.FormatUint(uint64(vout), 10) + "/status"
		},
		proofIsArray: false,
		namesSpend:   false, // it only ever confirms "unspent"; see bitailsOutputStatus
	},
}

// gateFor returns the pacing gate for a provider's free tier: WhatsOnChain
// 3 requests/sec, BananaBlocks 240/minute, Bitails 10/sec and 1,000/day.
func gateFor(name string) *gate {
	switch name {
	case WhatsOnChain:
		return newGate(time.Second/3, 0)
	case BananaBlocks:
		return newGate(time.Minute/240, 0)
	case Bitails:
		return newGate(time.Second/10, 1000)
	default:
		return newGate(time.Second, 0)
	}
}

// SourcePolicy is the restart-time policy for one source. Zero values retain
// the historical source policy for callers that do not load configuration.
type SourcePolicy struct {
	RatePerSec                               float64
	Burst                                    int
	RequestTimeout, CooldownMin, CooldownMax time.Duration
}
type Policies map[string]SourcePolicy

func defaultPolicy(name string) SourcePolicy {
	switch name {
	case WhatsOnChain:
		return SourcePolicy{3, 1, 20 * time.Second, time.Minute, time.Hour}
	case BananaBlocks:
		return SourcePolicy{4, 1, 20 * time.Second, time.Minute, time.Hour}
	case Bitails:
		return SourcePolicy{10, 1, 20 * time.Second, time.Minute, time.Hour}
	}
	return SourcePolicy{1, 1, 20 * time.Second, time.Minute, time.Hour}
}
func policyGate(name string, p SourcePolicy) *gate {
	d := defaultPolicy(name)
	if p.RatePerSec <= 0 {
		p.RatePerSec = d.RatePerSec
	}
	if p.Burst <= 0 {
		p.Burst = d.Burst
	}
	if p.CooldownMin <= 0 {
		p.CooldownMin = d.CooldownMin
	}
	if p.CooldownMax <= 0 {
		p.CooldownMax = d.CooldownMax
	}
	dailyCap := 0
	if name == Bitails {
		dailyCap = 1000
	}
	return newBurstGate(p.RatePerSec, p.Burst, dailyCap, p.CooldownMin, p.CooldownMax)
}

// client is one configured provider: its fixed endpoint shape, its
// resolved base URL, its own pacing gate, and the HTTP client it fetches
// with. See providers_http.go for fetchRaw/fetchProof, and spent.go for
// spentStatus.
type client struct {
	endpoint
	base string
	gate *gate
	http *http.Client
}

func newClient(ep endpoint, base string, g *gate, httpClient *http.Client) *client {
	if base == "" {
		base = ep.defaultBase
	}
	return &client{endpoint: ep, base: strings.TrimRight(base, "/"), gate: g, http: httpClient}
}

func providerHTTPClient() *http.Client {
	return providerHTTPClientWithTimeout(0)
}
func providerHTTPClientWithTimeout(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
}

// Providers holds one process-wide, rate-limited client per configured
// outside provider, in the order internal/config validated. Both
// internal/content and internal/spv share one *Providers instance (wired
// from cmd/anvil/main.go) so a provider's rate limit and Bitails' daily
// cap are enforced once process-wide, not once per call site.
type Providers struct {
	clients  []*client
	woc      *client
	logger   *slog.Logger
	mismatch *onceLimiter
}

// NewProviders builds the configured provider list. order must be
// non-empty, with valid, non-duplicate names. internal/config.Load
// already guarantees this for a loaded [providers] section (see
// internal/config/providers.go's finalizeProviders); it is re-checked
// here so a caller that builds a Providers directly — a test, or any
// future caller — gets a clear error instead of an out-of-range panic
// later. Pass DefaultOrder to get this package's default order.
func NewProviders(order []string, overrides URLOverrides, logger *slog.Logger) (*Providers, error) {
	return NewProvidersWithPolicies(order, overrides, logger, nil)
}

// NewProvidersWithPolicies applies per-source policy while preserving the
// legacy constructor's defaults for existing callers.
func NewProvidersWithPolicies(order []string, overrides URLOverrides, logger *slog.Logger, policies Policies) (*Providers, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if len(order) == 0 {
		return nil, fmt.Errorf("txsource: provider order must not be empty")
	}
	seen := make(map[string]bool, len(order))
	clients := make([]*client, 0, len(order))
	var woc *client
	for _, name := range order {
		ep, ok := endpoints[name]
		if !ok {
			return nil, fmt.Errorf("txsource: unknown provider %q", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("txsource: provider %q listed more than once", name)
		}
		seen[name] = true
		policy := policies[name]
		d := defaultPolicy(name)
		if policy.RequestTimeout <= 0 {
			policy.RequestTimeout = d.RequestTimeout
		}
		c := newClient(ep, baseOverride(name, overrides), policyGate(name, policy), providerHTTPClientWithTimeout(policy.RequestTimeout))
		clients = append(clients, c)
		if name == WhatsOnChain {
			woc = c
		}
	}
	if woc == nil {
		policy := policies[WhatsOnChain]
		d := defaultPolicy(WhatsOnChain)
		if policy.RequestTimeout <= 0 {
			policy.RequestTimeout = d.RequestTimeout
		}
		woc = newClient(endpoints[WhatsOnChain], overrides.WhatsOnChain, policyGate(WhatsOnChain, policy), providerHTTPClientWithTimeout(policy.RequestTimeout))
	}
	return &Providers{clients: clients, woc: woc, logger: logger, mismatch: newOnceLimiter(time.Minute)}, nil
}

// Names returns the configured provider order, a copy.
func (p *Providers) Names() []string {
	if p == nil {
		return nil
	}
	names := make([]string, len(p.clients))
	for i, c := range p.clients {
		names[i] = c.name
	}
	return names
}

func baseOverride(name string, o URLOverrides) string {
	switch name {
	case WhatsOnChain:
		return o.WhatsOnChain
	case BananaBlocks:
		return o.BananaBlocks
	case Bitails:
		return o.Bitails
	default:
		return ""
	}
}

// FetchRawTx tries each configured provider in order without waiting. If no
// provider answers and one or more were skipped only for their request gap,
// it waits, bounded by ctx, until the earliest may be ready and re-probes the
// whole queued set. Daily caps and 429 cool-downs remain skips. Provider
// errors, oversize replies, and bytes that do not hash to txid fall through.
func (p *Providers) FetchRawTx(ctx context.Context, txid string) ([]byte, string, error) {
	if p == nil {
		return nil, "", ErrMiss
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if !ValidTxid(txid) {
		return nil, "", fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	var raw []byte
	var source string
	var try func(int) (bool, *GateRefusal, error)
	try = func(i int) (bool, *GateRefusal, error) {
		c := p.clients[i]
		candidate, err := c.fetchRaw(ctx, txid)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, nil, ctxErr
			}
			var refusal *GateRefusal
			if errors.As(err, &refusal) {
				return false, refusal, nil
			}
			return false, nil, nil
		}
		if err := ctx.Err(); err != nil {
			return false, nil, err
		}
		if verr := verifyBytes(candidate, txid); verr != nil {
			if p.mismatch.allow(c.name) {
				p.logger.Warn("txsource: provider's raw tx bytes did not hash to the requested txid",
					"provider", c.name, "txid", txid, "err", verr)
			}
			return false, nil, nil
		}
		raw, source = candidate, c.name
		return true, nil, nil
	}

	queued := make([]PacedProvider, 0, len(p.clients))
	for i := range p.clients {
		done, refusal, err := try(i)
		if err != nil {
			return nil, "", err
		}
		if done {
			return raw, source, nil
		}
		if refusal != nil && !refusal.DailyCap && !refusal.Cooldown {
			queued = append(queued, PacedProvider{Index: i, Until: refusal.Until})
		}
	}
	done, err := WaitForPacedProviders(ctx, queued, func(i int) (bool, *GateRefusal, error) {
		done, refusal, err := try(i)
		if refusal != nil && (refusal.DailyCap || refusal.Cooldown) {
			refusal = nil
		}
		return done, refusal, err
	})
	if err != nil {
		return nil, "", err
	}
	if done {
		return raw, source, nil
	}
	return nil, "", fmt.Errorf("%w: no configured provider had it", ErrMiss)
}

// Proof is one provider's merkle-proof reply, normalized to the TSC-ish
// shape every configured provider uses: an index into the block's
// transactions, the sibling hashes up from it, and — except BananaBlocks,
// whose target is the merkle root rather than the block hash; see
// TargetIsHash — the display-order hash of the block it's in.
type Proof struct {
	Index        uint64
	Nodes        []string
	TargetHash   string // display-order target; a block hash when TargetIsHash, otherwise usually a merkle root
	TargetIsHash bool
	Source       string
}

// FetchProof tries each configured provider's proof endpoint in order,
// the same way FetchRawTx walks the list, returning the first one that
// answers with a well-formed proof naming this txid. It does not itself
// confirm the proof is valid for any particular block — that is the job
// of the existing SPV verification path (internal/spv.Validator,
// internal/api's fetchedBEEFVerified / fetchedBEEFSPVVerified) once a BEEF
// is built from it: a provider's proof for the wrong block fails there and
// is never cached or served.
func (p *Providers) FetchProof(ctx context.Context, txid string) (*Proof, error) {
	if p == nil {
		return nil, ErrMiss
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ValidTxid(txid) {
		return nil, fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	var accepted *Proof
	err := p.fetchProofEach(ctx, txid, func(proof Proof) error {
		copy := proof
		accepted = &copy
		return nil
	})
	if err != nil {
		return nil, err
	}
	return accepted, nil
}

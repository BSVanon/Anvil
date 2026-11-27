package txsource

import (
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
	// SpentStatus. Nil for WhatsOnChain: its spent-status check is a
	// separate, pre-existing path kept in internal/spendwatch/woc.go, not
	// part of this package.
	spentPath func(base, txid string, vout uint32) string
}

var endpoints = map[string]endpoint{
	WhatsOnChain: {
		name:         WhatsOnChain,
		defaultBase:  "https://api.whatsonchain.com/v1/bsv/main",
		rawPath:      func(base, txid string) string { return base + "/tx/" + txid + "/hex" },
		proofPath:    func(base, txid string) string { return base + "/tx/" + txid + "/proof/tsc" },
		proofIsArray: true,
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

// client is one configured provider: its fixed endpoint shape, its
// resolved base URL, its own pacing gate, and the HTTP client it fetches
// with. See providers_http.go for fetchRaw/fetchProof.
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

// Providers holds one process-wide, rate-limited client per configured
// outside provider, in the order internal/config validated. Both
// internal/content and internal/spv share one *Providers instance (wired
// from cmd/anvil/main.go) so a provider's rate limit and Bitails' daily
// cap are enforced once process-wide, not once per call site.
type Providers struct {
	clients  []*client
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
	if logger == nil {
		logger = slog.Default()
	}
	if len(order) == 0 {
		return nil, fmt.Errorf("txsource: provider order must not be empty")
	}
	seen := make(map[string]bool, len(order))
	clients := make([]*client, 0, len(order))
	for _, name := range order {
		ep, ok := endpoints[name]
		if !ok {
			return nil, fmt.Errorf("txsource: unknown provider %q", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("txsource: provider %q listed more than once", name)
		}
		seen[name] = true
		clients = append(clients, newClient(ep, baseOverride(name, overrides), gateFor(name), &http.Client{Timeout: 20 * time.Second}))
	}
	return &Providers{clients: clients, logger: logger, mismatch: newOnceLimiter(time.Minute)}, nil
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

// FetchRawTx tries each configured provider in order, skipping one that
// is paced, capped, or 429-cooling-down, and treating a non-200 status, an
// oversize reply, or bytes that don't hash to txid exactly like that
// provider being unreachable: it moves on to the next one. Returns the
// verified bytes and the provider's name, or an error wrapping ErrMiss
// once every configured provider has been tried without success.
func (p *Providers) FetchRawTx(txid string) ([]byte, string, error) {
	if p == nil {
		return nil, "", ErrMiss
	}
	if !ValidTxid(txid) {
		return nil, "", fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	for _, c := range p.clients {
		raw, err := c.fetchRaw(txid)
		if err != nil {
			continue
		}
		if verr := verifyBytes(raw, txid); verr != nil {
			if p.mismatch.allow(c.name) {
				p.logger.Warn("txsource: provider's raw tx bytes did not hash to the requested txid",
					"provider", c.name, "txid", txid, "err", verr)
			}
			continue
		}
		return raw, c.name, nil
	}
	return nil, "", fmt.Errorf("%w: no configured provider had it", ErrMiss)
}

// SpentStatus asks name's spent-output endpoint for txid:vout, through
// that provider's existing client — the same gate FetchRawTx/FetchProof
// already use for it (pacing, 429 back-off, Bitails' daily cap), so a
// spent-status check counts against the same process-wide budget as every
// other call to that provider: no second limiter. Only BananaBlocks and
// Bitails are wired for this; WhatsOnChain's spent-status check is a
// separate, pre-existing path kept in internal/spendwatch/woc.go, so
// name == WhatsOnChain, or any name not present in this Providers'
// configured order, returns ErrMiss here exactly like an unreachable
// provider — a caller tries its next source either way. A 429 or the
// provider's own pacing refusing the call both surface as the bare,
// unwrapped ErrMiss (never attempted or not yet resolved); every other
// failure (a reply that doesn't parse or doesn't name a usable spend) is
// wrapped, so a caller that cares can tell "paced" apart from "asked and
// got nothing usable" — internal/spendwatch uses this to count a second
// opinion skipped for pacing without miscounting a provider that simply
// does not know.
func (p *Providers) SpentStatus(name, txid string, vout uint32) (spent bool, spendingTxid string, confirmed bool, err error) {
	if p == nil {
		return false, "", false, ErrMiss
	}
	if !ValidTxid(txid) {
		return false, "", false, fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	for _, c := range p.clients {
		if c.name != name || c.spentPath == nil {
			continue
		}
		return c.spentStatus(txid, vout)
	}
	return false, "", false, ErrMiss
}

// Proof is one provider's merkle-proof reply, normalized to the TSC-ish
// shape every configured provider uses: an index into the block's
// transactions, the sibling hashes up from it, and — except BananaBlocks,
// whose target is the merkle root rather than the block hash; see
// TargetIsHash — the display-order hash of the block it's in.
type Proof struct {
	Index        uint64
	Nodes        []string
	TargetHash   string // display-order block hash; "" when TargetIsHash is false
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
func (p *Providers) FetchProof(txid string) (*Proof, error) {
	if p == nil {
		return nil, ErrMiss
	}
	if !ValidTxid(txid) {
		return nil, fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	for _, c := range p.clients {
		proof, err := c.fetchProof(txid)
		if err != nil {
			continue
		}
		return proof, nil
	}
	return nil, fmt.Errorf("%w: no configured provider had a proof", ErrMiss)
}

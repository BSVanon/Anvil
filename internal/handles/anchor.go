package handles

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type AnchorOutcome uint8

const (
	AnchorOK AnchorOutcome = iota + 1
	AnchorNoHandles
	AnchorNonConforming
	AnchorAbsent
	AnchorUnavailable
	AnchorPinMismatch
)

type Anchor struct {
	Domain       Domain
	CertifierKey string
	HandlesMajor int
	ResolveURL   string
	MessageBox   string
	FetchedAt    time.Time
	Pinned       bool
	Epoch        uint64
}

type Anchors interface {
	Lookup(ctx context.Context, d Domain, maxAge time.Duration) (Anchor, AnchorOutcome)
}

const (
	DefaultManifestCacheSecs   = 300
	DefaultManifestTimeoutSecs = 5
	negativeAnchorAge          = 60 * time.Second
	anchorRetryFloor           = 10 * time.Second
	maxAnchorFetches           = 4
)

// AnchorOptions configures a node's shared anchor reader. Zero durations use
// the defaults. Transport and Now allow deterministic in-process fixtures.
type AnchorOptions struct {
	CacheAge  time.Duration
	Timeout   time.Duration
	TrustPins []string
	Transport http.RoundTripper
	Now       func() time.Time
}

type anchorResult struct {
	anchor  Anchor
	outcome AnchorOutcome
}

type anchorFlight struct {
	done   chan struct{}
	result anchorResult
}

type anchorState struct {
	flight    *anchorFlight
	answer    anchorResult
	checkedAt time.Time
	retryAt   time.Time
	// Keep the last accepted key across failed fetches and negative entries.
	lastKey string
	epoch   uint64
}

func (s *anchorState) answerFresh(now time.Time, maxAge time.Duration) bool {
	switch s.answer.outcome {
	case AnchorOK:
		return s.answer.anchor.Epoch == s.epoch && now.Sub(s.answer.anchor.FetchedAt) < maxAge
	case AnchorNoHandles, AnchorNonConforming, AnchorAbsent:
		return now.Sub(s.checkedAt) < negativeAnchorAge
	default:
		return false
	}
}

// AnchorReader is shared by the node's anchor callers. Its pin policy is
// fixed at construction.
type AnchorReader struct {
	client   *http.Client
	now      func() time.Time
	cacheAge time.Duration
	pins     map[Domain]string

	mu         sync.Mutex
	domains    map[Domain]*anchorState
	inFlight   int
	mismatches atomic.Uint64
}

var _ Anchors = (*AnchorReader)(nil)

func NewAnchorReader(opts AnchorOptions) (*AnchorReader, error) {
	pins, err := parseTrustPins(opts.TrustPins)
	if err != nil {
		return nil, err
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.CacheAge == 0 {
		opts.CacheAge = DefaultManifestCacheSecs * time.Second
	}
	if opts.Timeout == 0 {
		opts.Timeout = DefaultManifestTimeoutSecs * time.Second
	}
	return &AnchorReader{
		client: anchorHTTPClient(opts.Timeout, opts.Transport), now: opts.Now, cacheAge: opts.CacheAge,
		pins: pins, domains: make(map[Domain]*anchorState),
	}, nil
}

// AnchorPinMismatchCount returns the anchor_pin_mismatch counter.
func (r *AnchorReader) AnchorPinMismatchCount() uint64 { return r.mismatches.Load() }

// Lookup uses the configured cache age when maxAge is zero.
func (r *AnchorReader) Lookup(ctx context.Context, d Domain, maxAge time.Duration) (Anchor, AnchorOutcome) {
	if maxAge == 0 {
		maxAge = r.cacheAge
	}
	maxAge = min(maxAge, r.cacheAge)
	// A stale result allows one more lookup through the current domain state.
	for range 2 {
		result := r.lookup(ctx, d, maxAge)
		if result.outcome != 0 {
			return result.anchor, result.outcome
		}
	}
	return Anchor{}, AnchorUnavailable
}

func (r *AnchorReader) lookup(ctx context.Context, d Domain, maxAge time.Duration) anchorResult {
	if ctx.Err() != nil {
		return anchorResult{outcome: AnchorUnavailable}
	}
	r.mu.Lock()
	state := r.domains[d]
	if state != nil {
		if flight := state.flight; flight != nil {
			r.mu.Unlock()
			select {
			case <-flight.done:
				result := flight.result
				if result.outcome == AnchorUnavailable || result.outcome == AnchorPinMismatch {
					return result
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				if result == state.answer && state.answerFresh(r.now(), maxAge) {
					return result
				}
				return anchorResult{}
			case <-ctx.Done():
				return anchorResult{outcome: AnchorUnavailable}
			}
		}
		now := r.now()
		if state.answerFresh(now, maxAge) {
			answer := state.answer
			r.mu.Unlock()
			return answer
		}
		if now.Before(state.retryAt) {
			r.mu.Unlock()
			return anchorResult{outcome: AnchorUnavailable}
		}
	}
	if r.inFlight == maxAnchorFetches {
		r.mu.Unlock()
		return anchorResult{outcome: AnchorUnavailable}
	}
	if state == nil {
		state = &anchorState{}
		r.domains[d] = state
	}
	flight := &anchorFlight{done: make(chan struct{})}
	state.flight = flight
	r.inFlight++
	r.mu.Unlock()

	a, outcome := fetchAnchor(ctx, r.client, d)
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if pin, ok := r.pins[d]; ok && outcome == AnchorOK {
		if pin != a.CertifierKey {
			r.mismatches.Add(1)
			a, outcome = Anchor{}, AnchorPinMismatch
		} else {
			a.Pinned = true
		}
	}
	if outcome == AnchorOK {
		if a.CertifierKey != state.lastKey {
			state.lastKey = a.CertifierKey
			state.epoch++
		}
		a.Epoch, a.FetchedAt = state.epoch, now
	}
	result := anchorResult{anchor: a, outcome: outcome}
	state.answer = anchorResult{}
	state.retryAt = time.Time{}
	if outcome == AnchorUnavailable || outcome == AnchorPinMismatch {
		state.retryAt = now.Add(anchorRetryFloor)
	} else {
		state.answer, state.checkedAt = result, now
	}
	flight.result = result
	close(flight.done)
	state.flight = nil
	r.inFlight--
	if outcome == AnchorOK && !state.answerFresh(now, maxAge) {
		return anchorResult{}
	}
	return result
}

var errTrustPins = errors.New("handles.trust_pins must list at most 256 unique domains as fqdn=66hex with valid compressed public keys")

// ValidateTrustPins checks the same pin policy used by NewAnchorReader.
func ValidateTrustPins(entries []string) error {
	_, err := parseTrustPins(entries)
	return err
}

func parseTrustPins(entries []string) (map[Domain]string, error) {
	if len(entries) > 256 {
		return nil, errTrustPins
	}
	pins := make(map[Domain]string, len(entries))
	for _, entry := range entries {
		host, key, _ := strings.Cut(entry, "=")
		domain, err := ParseDomain(host)
		key = anchorKey(key)
		if err != nil || key == "" || pins[domain] != "" {
			return nil, errTrustPins
		}
		pins[domain] = key
	}
	return pins, nil
}

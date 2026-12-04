package relay

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

const (
	// MaxResponseBytes caps the destination's answer body the relay returns.
	MaxResponseBytes = 64 << 10

	// maxResponseHeaderBytes is the most the transport reads of the answer
	// headers before it gives up on the destination.
	maxResponseHeaderBytes = 16 << 10

	// DefaultMaxInFlight is the node-wide relay concurrency when Options does
	// not set one.
	DefaultMaxInFlight = 64

	// MaxInFlightPerOwner is the most relays one identity has in flight.
	MaxInFlightPerOwner = 4
)

// Errors Forward and the validators return. None carries the destination.
// Every failure after the destination parsed is ErrUnreachable, whatever its
// cause, so a caller learns nothing of the node's resolver, its network or
// the destination.
var (
	ErrBadRequest       = errors.New("relay: bad request")
	ErrBodyTooLarge     = errors.New("relay: body too large")
	ErrHeaderRefused    = errors.New("relay: header not passed")
	ErrRateLimited      = errors.New("relay: rate limited")
	ErrRedirect         = errors.New("relay: destination redirected")
	ErrResponseTooLarge = errors.New("relay: response too large")
	ErrUnreachable      = errors.New("relay: destination unreachable")
)

// Options are the relay settings.
type Options struct {
	MaxBodyBytes      int
	PerOwnerPerMinute int
	// MaxInFlight is the node-wide limit on relays in flight; zero is
	// DefaultMaxInFlight.
	MaxInFlight int
	// Timeout is the overall deadline of one relay, the answer body
	// included; zero is netguard.DefaultPublicTimeout.
	Timeout time.Duration
	// TLSConfig is cloned for the destination's TLS handshake; nil uses the
	// system roots. Tests set it.
	TLSConfig *tls.Config
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Relay forwards bodies. It holds no destination state.
type Relay struct {
	opts    Options
	limiter *limiter
	flights *flights
	client  *http.Client
}

// New returns a relay. Its client is the public netguard client on the
// process-wide network, so the proxy mode, the public address guard and
// class-only errors apply; redirects are never followed, and the answer
// headers are capped.
func New(opts Options) *Relay {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.MaxInFlight < 1 {
		opts.MaxInFlight = DefaultMaxInFlight
	}
	if opts.Timeout <= 0 {
		opts.Timeout = netguard.DefaultPublicTimeout
	}
	client := netguard.PublicClient(netguard.Options{
		Timeout:                opts.Timeout,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
		TLSConfig:              opts.TLSConfig,
	})
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Relay{opts: opts, limiter: newLimiter(opts.Now), flights: newFlights(opts.MaxInFlight), client: client}
}

// MaxBodyBytes is the largest body Forward accepts.
func (r *Relay) MaxBodyBytes() int { return r.opts.MaxBodyBytes }

// Allow takes one of owner's relays for the minute. When none is left it
// reports how long until the next, in whole seconds, at least one.
func (r *Relay) Allow(owner string) (bool, time.Duration) {
	return r.limiter.take(owner, r.opts.PerOwnerPerMinute)
}

// Acquire takes an in-flight slot for owner, or reports false when owner has
// MaxInFlightPerOwner relays in flight or the node has MaxInFlight. The
// caller calls release when the relay ends.
func (r *Relay) Acquire(owner string) (release func(), ok bool) {
	return r.flights.acquire(owner)
}

// Request is one relay. Header is the validated pass-through header.
type Request struct {
	Destination string
	Body        []byte
	ContentType string
	Header      http.Header
}

// Response is the destination's answer: its status, its Content-Type and
// payment answer headers, and its body.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Forward posts req.Body to req.Destination and returns the answer. It checks
// the whole request again (the destination with ParseDestination, the
// content type, the headers); the dial checks every resolved address. The
// whole call, the answer body included, runs under one deadline.
func (r *Relay) Forward(ctx context.Context, req Request) (*Response, error) {
	if len(req.Body) > r.opts.MaxBodyBytes {
		return nil, ErrBodyTooLarge
	}
	dest, err := ParseDestination(req.Destination)
	if err != nil {
		return nil, err
	}
	if err := ValidateContentType(req.ContentType); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
	defer cancel()
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, dest.String(), bytes.NewReader(req.Body))
	if err != nil {
		return nil, ErrDestination
	}
	if req.ContentType != "" {
		out.Header.Set("Content-Type", req.ContentType)
	}
	if err := copyHeaders(out.Header, req.Header); err != nil {
		return nil, err
	}
	// An empty value stops net/http adding its own agent string.
	out.Header["User-Agent"] = []string{""}
	resp, err := netguard.PublicDo(r.client, out)
	if err != nil {
		return nil, ErrUnreachable
	}
	defer resp.Body.Close()
	// A 101 hands the connection over as the body, which no client timeout or
	// request context ends. Closing it at the deadline bounds every read, and
	// a 1xx final answer is refused outright.
	stop := context.AfterFunc(ctx, func() { _ = resp.Body.Close() })
	defer stop()
	if resp.StatusCode < http.StatusOK {
		return nil, ErrUnreachable
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, ErrRedirect
	}
	headers, err := answerHeaders(resp.Header)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil || ctx.Err() != nil {
		return nil, ErrUnreachable
	}
	if len(body) > MaxResponseBytes {
		return nil, ErrResponseTooLarge
	}
	return &Response{Status: resp.StatusCode, Header: headers, Body: body}, nil
}

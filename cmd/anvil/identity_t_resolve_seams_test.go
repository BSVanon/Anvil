package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/handles"
	"github.com/stretchr/testify/require"
)

// 3.1a registers a fresh adapter to Anchors.Lookup for each discovery arm.
// The adapter maps AnchorOK to Found and AnchorUnavailable to Unavailable.
var identityT3_1aAnchor = func(f *identityTResolveFixture) func(context.Context, string, time.Duration) (certifier string, outcome identityTOutcome) {
	reader, err := handles.NewAnchorReader(handles.AnchorOptions{Transport: f.hosts})
	require.NoError(f.t, err)
	return func(ctx context.Context, domain string, maxAge time.Duration) (string, identityTOutcome) {
		d, err := handles.ParseDomain(domain)
		require.NoError(f.t, err)
		anchor, outcome := reader.Lookup(ctx, d, maxAge)
		if outcome == handles.AnchorOK {
			return anchor.CertifierKey, identityTFound
		}
		return "", identityTUnavailable
	}
}

// 3.1d mounts the real route and wires the resolver dependencies that inject a
// hold, candidate enumeration failure, clock or anchor change. RT-27
// uses cacheClock and identityTNegativeTTL for the negative cache lifetime,
// then rotateAnchor to advance the anchor generation with the clock held.
var identityT3_1dRoute func(*identityTResolveFixture)

func identityTMissingSeam(seam string, rules []string) error {
	var result error
	for _, rule := range rules {
		result = errors.Join(result, faultCheckRule(rule, seam+" is not registered", false))
	}
	return result
}

func identityTRequiredResolveSeam(id, subject string) string {
	// D-3.1-j is the v3.12.0 extension. Its codec must be available for the
	// real-peer positives and for the route's privacy and cache checks.
	switch id {
	case "RT-18", "RT-20", "RT-23", "RT-26", "RT-27", "RT-28", "RT-29":
		if identityTWriteExactPeer == nil {
			return "v3.12.0 exact peer codec"
		}
	case "RT-19", "RT-21", "RT-22", "RT-24":
		if subject != "in-process" && identityTWriteExactPeer == nil {
			return "v3.12.0 exact peer codec"
		}
	}
	if subject == "resolve-http" && identityT3_1dRoute == nil {
		return "3.1d route adapter"
	}
	return ""
}

const identityTHoldTimeout = 5 * time.Second

func identityTWaitFailure(ctx context.Context, step string) error {
	return faultTripwireError{cause: fmt.Errorf("%s: %w", step, ctx.Err())}
}

// 3.1b calls beforeReturn for RT-19 after branch and decision evidence is
// collected. 3.1c first reports the peers that confirmed absence through
// afterPeerReplies, once every selected reply has been read and classified.
// Call beforeReturn outside mutation locks, before the generation recheck
// and publication. Adapters must unwind on cancellation so teardown can join.
func identityTRunHeld(ctx context.Context, f *identityTResolveFixture, rule string, evidence func() error, change func()) (identityTResolveResult, error) {
	ctx, cancel := context.WithTimeout(ctx, identityTHoldTimeout)
	entered, release := make(chan error), make(chan struct{})
	left := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	recordExit := sync.OnceFunc(func() { close(left) })
	var calls sync.WaitGroup
	defer func() {
		cancel()
		unblock()
		calls.Wait()
		f.beforeReturn = nil
	}()
	f.beforeReturn = func(callCtx context.Context) error {
		defer recordExit()
		select {
		case entered <- evidence():
		case <-release:
			return nil
		case <-callCtx.Done():
			return callCtx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-release:
			return nil
		case <-callCtx.Done():
			return callCtx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// The hook can be set after a positive control. Adapters read it when
	// the decision reaches the hold point, including after a restart.
	api, q := f.resolver(), f.query(identityTTarget)
	done := make(chan identityTResolveResult, 1)
	calls.Go(func() { done <- api.resolve(ctx, q) })
	select {
	case got := <-done:
		if ctx.Err() != nil {
			return got, identityTWaitFailure(ctx, "decision hold was not reached")
		}
		return got, faultCheckRule(rule, "resolve returned before the decision hold", false)
	case <-ctx.Done():
		return identityTResolveResult{}, identityTWaitFailure(ctx, "decision hold was not reached")
	case err := <-entered:
		if err != nil {
			return identityTResolveResult{}, err
		}
	}
	if ctx.Err() != nil {
		return identityTResolveResult{}, identityTWaitFailure(ctx, "decision exhausted its hold deadline")
	}
	change()
	if ctx.Err() != nil {
		return identityTResolveResult{}, identityTWaitFailure(ctx, "mutation did not finish while the decision was held")
	}
	select {
	case <-left:
		return identityTResolveResult{}, faultTripwireError{cause: errors.New("adapter left the hold before mutation completed")}
	default:
	}
	// Unblock the held request before awaiting its result.
	unblock()
	select {
	case got := <-done:
		if ctx.Err() != nil {
			return got, identityTWaitFailure(ctx, "held decision did not return")
		}
		return got, nil
	case <-ctx.Done():
		return identityTResolveResult{}, identityTWaitFailure(ctx, "held decision did not return")
	}
}

type identityTHoldTestAdapter func(context.Context, identityTResolveRequest) identityTResolveResult

func (a identityTHoldTestAdapter) resolve(ctx context.Context, q identityTResolveRequest) identityTResolveResult {
	return a(ctx, q)
}

func TestIdentityTPostCollectionHold(t *testing.T) {
	for _, classified := range []bool{false, true} {
		name := "exact POST arrivals alone"
		if classified {
			name = "both replies classified"
		}
		t.Run(name, func(t *testing.T) {
			f := &identityTResolveFixture{t: t, identityTFixture: newIdentityTFixture(t)}
			p := &identityTResolvePeers{f: f, urls: []string{"https://a.example.test", "https://b.example.test"}}
			witness := p.observeConfirmedReplies("RR9", identityTTarget)
			p.requests = []identityTPeerRequest{{peer: 0, exact: true}, {peer: 1, exact: true}}
			f.subjectAPI = identityTHoldTestAdapter(func(ctx context.Context, q identityTResolveRequest) identityTResolveResult {
				if classified {
					f.afterPeerReplies(q, p.urls)
				}
				_ = f.beforeReturn(ctx)
				return identityTResolveResult{outcome: identityTUnavailable}
			})
			changed := false
			_, err := identityTRunHeld(t.Context(), f, "RR9", witness, func() { changed = true })
			require.Equal(t, classified, changed)
			got, harnessErr := faultClassify(err, []string{"RR9"})
			require.NoError(t, harnessErr)
			if classified {
				require.NoError(t, err)
			} else {
				require.Contains(t, got, "RR9")
			}
		})
	}
}

func TestIdentityTHoldJoinsOnTimeout(t *testing.T) {
	f := &identityTResolveFixture{t: t, identityTFixture: newIdentityTFixture(t)}
	finished := make(chan struct{})
	f.subjectAPI = identityTHoldTestAdapter(func(ctx context.Context, _ identityTResolveRequest) identityTResolveResult {
		defer close(finished)
		<-ctx.Done()
		return identityTResolveResult{outcome: identityTUnavailable}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := identityTRunHeld(ctx, f, "RR9", func() error { return nil }, func() { t.Fatal("mutation ran without a hold") })
	var tripwire faultTripwireError
	require.ErrorAs(t, err, &tripwire)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	select {
	case <-finished:
	default:
		t.Fatal("adapter is still active after the helper returned")
	}
}

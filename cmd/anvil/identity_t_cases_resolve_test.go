package main

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type identityTResolveCase struct {
	id            string
	rules         []string
	slots         int
	owner         string
	coreAuthority bool
	run           func(*identityTResolveFixture) error
}

var identityTResolveCases = []identityTResolveCase{
	{"RT-16", []string{"RR12"}, 1, "3.1a", false, identityTRedirectAnchor},
	{"RT-17", []string{"RR11"}, 1, "3.1b", false, identityTFreshCallers},
	{"RT-18", []string{"RR9"}, 1, "3.1c", false, identityTLateBinding},
	{"RT-19", []string{"RR9", "RR10"}, 1, "3.1b", true, identityTRollbackResolve},
	{"RT-20", []string{"RR9"}, 0, "3.1c", false, identityTChangingPeers},
	{"RT-21", []string{"RR10"}, 1, "3.1b", true, identityTRestartRevocation},
	{"RT-22", []string{"RR10"}, 1, "3.1b", true, identityTOrphanRevocation},
	{"RT-23", []string{"RR9"}, 0, "3.1c", false, identityTIncompleteRound},
	{"RT-24", []string{"RR12"}, 65, "3.1b", true, identityTProtectedResolve},
	{"RT-25", []string{"RR6", "RR9"}, 1, "3.1b", false, identityTUnreadableCandidate},
	{"RT-26", []string{"RR9"}, 2, "3.1c", false, identityTExactConfirmation},
	{"RT-27", []string{"RR9"}, 0, "3.1d", false, identityTCacheControl},
	{"RT-28", []string{"RR12", "RR14"}, 1, "3.1d", false, identityTPeerPrivacy},
	{"RT-29", []string{"RR9"}, 1, "3.1c", false, identityTLoneNode},
}

const (
	identityTLaunchHTTP    = "resolve-http-launch"
	identityTLaunchProcess = "in-process-launch"
)

func identityTRunResolveCases(s *faultSuite) {
	for _, tc := range identityTResolveCases {
		subjects := []string{"resolve-http"}
		if tc.owner != "3.1d" {
			subjects = append(subjects, "in-process")
		}
		if tc.coreAuthority {
			subjects = append(subjects, "in-process-peer-authority")
		}
		if tc.id == "RT-24" {
			subjects = append(subjects, "peer-lookup")
		}
		slots, launchCase := identityTLaunchSlots[tc.id]
		if launchCase {
			subjects = append(subjects, identityTLaunchHTTP, identityTLaunchProcess)
		}
		s.run(tc.id, subjects, tc.rules, func(t *testing.T, subject string) error {
			if subject == identityTLaunchHTTP || subject == identityTLaunchProcess {
				return identityTRunLaunchCase(t, tc, subject, slots)
			}
			if subject == "peer-lookup" {
				return identityTExactPeerPublicView(t)
			}
			if subject == "in-process" && tc.id == "RT-16" {
				if identityT3_1aAnchor == nil {
					return identityTMissingSeam("3.1a anchor lookup", tc.rules)
				}
			} else if subject != "resolve-http" && identityTInProcessResolve[tc.id] == nil {
				return identityTMissingSeam("3.1b in-process resolver", tc.rules)
			}
			if seam := identityTRequiredResolveSeam(tc.id, subject); seam != "" {
				return identityTMissingSeam(seam, tc.rules)
			}
			var factory identityTResolveFactory
			if subject != "resolve-http" {
				factory = identityTInProcessResolve[tc.id]
			}
			f := newIdentityTResolveFixture(t, factory, tc.slots)
			f.inProcess = subject != "resolve-http"
			f.coreAuthority = subject == "in-process" && tc.coreAuthority
			if subject == "resolve-http" {
				f.routeSeams = identityT3_1dRoute
				f.subjectAPI = nil
			}
			if tc.id == "RT-16" && f.inProcess {
				return tc.run(f)
			}
			return errors.Join(tc.run(f), f.control(tc.rules...))
		})
	}
	s.run("RT-HTTP-Control", []string{"resolve-http"}, []string{"RR1"}, identityTHTTPPositiveControl)
}

func identityTRedirectAnchor(f *identityTResolveFixture) error {
	admitted := f.admit(1, identityTTarget, identityTDomain, false, false)
	f.redirect.Store(true)
	// Show that the redirect is a working path through the fake transport.
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodGet, "https://"+identityTDomain+"/manifest.json", nil)
	require.NoError(f.t, err)
	resp, err := netguard.PublicClient(netguard.Options{}).Do(req)
	require.NoError(f.t, err)
	require.NoError(f.t, resp.Body.Close())
	require.Equal(f.t, http.StatusOK, resp.StatusCode)
	require.Equal(f.t, identityTRedirectHost, resp.Request.URL.Host)
	require.EqualValues(f.t, 1, f.redirectHits.Swap(0))
	f.manifestHits.Store(0)

	// Public HTTP uses the explicit certifier (§3.1a/d). Discovery runs
	// directly through 3.1a's anchor interface.
	if !f.inProcess {
		got := f.resolve(identityTTarget)
		return errors.Join(f.wantFound("RR12", "explicit-certifier binding", got, admitted),
			faultCheckRule("RR12", "public route fetched a manifest", f.manifestHits.Load() == 0))
	}
	ctx := f.t.Context()
	key, outcome := identityT3_1aAnchor(f)(ctx, identityTDomain, time.Minute)
	refused := outcome == identityTUnavailable && key == "" && f.manifestHits.Load() > 0 && f.redirectHits.Load() == 0

	f.redirect.Store(false)
	f.manifestHits.Store(0)
	// Use a fresh anchor reader so the retry floor cannot mask this fetch.
	key, outcome = identityT3_1aAnchor(f)(ctx, identityTDomain, time.Minute)
	return errors.Join(faultCheckRule("RR12", "anchor accepted or contacted the other origin", refused),
		faultCheckRule("RR12", "same-origin manifest failed to establish the expected anchor",
			outcome == identityTFound && key == f.certifierID() && f.manifestHits.Load() > 0 && f.redirectHits.Load() == 0))
}

func identityTLateBinding(f *identityTResolveFixture) error {
	p := newIdentityTResolvePeers(f)
	p.expect(f.query("before-admission-control"), nil, identityTPeerExact)
	p.fullRound()
	control := f.resolve("before-admission-control")
	p.expect(f.query(identityTTarget), nil, identityTPeerExact)
	if f.launch != nil {
		var admitted *transaction.Transaction
		before, held := identityTRunHeld(f.t.Context(), f, "RR9", identityTLaunchHold, func() {
			admitted = f.admit(1, identityTTarget, identityTDomain, false, false)
		})
		if held != nil {
			return held
		}
		during := f.wantLaunchUnavailable("RR9", "full round during target admission", before)
		if before.outcome == identityTFound {
			during = f.wantFound("RR9", "current binding during target admission", before, admitted)
		}
		return errors.Join(
			f.wantLaunchUnavailable("RR9", "full round before control admission", control),
			during, f.wantFound("RR9", "binding after target admission", f.resolve(identityTTarget), admitted),
			f.launchAdmit(2, "before-admission-control", "RR9"))
	}
	witness := p.observeConfirmedReplies("RR9", identityTTarget)
	first, held := identityTRunHeld(f.t.Context(), f, "RR9", witness, func() {
		f.admit(1, identityTTarget, identityTDomain, false, false)
	})
	if held != nil {
		return held
	}
	next := f.resolve(identityTTarget)
	return errors.Join(identityTWant("RR9", "authoritative miss before admission", control, identityTNotFound),
		faultCheckRule("RR9", "late admission let an obsolete negative escape",
			first.outcome == identityTUnavailable || first.outcome == identityTFound),
		identityTWant("RR9", "published binding supersedes the earlier negative", next, identityTFound))
}

const identityTNegativeTTL = 2 * time.Second

func identityTCacheControl(f *identityTResolveFixture) error {
	peers := newIdentityTResolvePeers(f)
	peers.fullRound()
	var offset atomic.Int64
	start := time.Now()
	f.cacheClock = func() time.Time { return start.Add(time.Duration(offset.Load())) }

	peers.expect(f.query("cache-miss"), nil, identityTPeerExact)
	if f.launch != nil {
		return identityTLaunchCacheControl(f, peers, &offset)
	}
	before := f.resolve("cache-miss")
	initial := peers.confirmedSince(0)
	count := len(peers.capture())
	cached := f.resolve("cache-miss")
	withinTTL := faultCheckRule("RR9", "confirmed negative was not reused within its cache lifetime", len(peers.capture()) == count)
	offset.Add(int64(identityTNegativeTTL + time.Second))
	expired := f.resolve("cache-miss")
	expiry := peers.confirmedSince(count)

	count = len(peers.capture())
	var rotation error
	if f.rotateAnchor == nil {
		rotation = identityTMissingSeam("3.1a anchor rotation through the 3.1d route", []string{"RR9"})
	} else {
		f.rotateAnchor()
		rotated := f.resolve("cache-miss")
		rotation = errors.Join(identityTWant("RR9", "negative after anchor rotation", rotated, identityTNotFound),
			peers.confirmedSince(count))
	}

	result := errors.Join(initial, withinTTL, expiry, rotation,
		identityTWant("RR9", "initial confirmed negative", before, identityTNotFound),
		identityTWant("RR9", "cached confirmed negative", cached, identityTNotFound),
		identityTWant("RR9", "negative rechecked after expiry", expired, identityTNotFound))
	peers.expect(f.query(identityTTarget), nil, identityTPeerDeferred)
	for range 2 {
		previousRequests := len(peers.capture())
		got := f.resolve(identityTTarget)
		result = errors.Join(result, identityTWant("RR9", "route without negative authority", got, identityTUnavailable),
			faultCheckRule("RR9", "unavailable response is missing Cache-Control: no-store",
				got.header.Get("Cache-Control") == "no-store"),
			faultCheckRule("RR9", "unavailable answer was reused without asking the peers",
				len(peers.capture()) > previousRequests))
	}
	return result
}

func identityTLoneNode(f *identityTResolveFixture) error {
	peers := newIdentityTResolvePeers(f)
	peers.round(nil, 0, 0)
	var reads func() int32
	if f.launch != nil {
		reads = f.observeCandidateReads(identityTTarget)
	}
	zero := f.resolve(identityTTarget)
	var repeated error
	if f.launch != nil {
		repeated = f.launchMissAgain(identityTTarget, "repeated zero-peer miss", reads)
	}
	peers.selfRound()
	selfBefore := peers.selfLookups.Load()
	lone := f.resolve(identityTTarget)
	f.admit(1, "revoked-alone", identityTDomain, false, false)
	f.mineRevocation(1)
	revokedAlone := f.resolve("revoked-alone")
	peers.round([]string{f.ownOrigin, peers.urls[0]}, 2, 0)
	selfAndPeer := f.resolve(identityTTarget)
	selfExcluded := peers.selfLookups.Load() == selfBefore && len(peers.capture()) == 0

	peers.expect(f.query(identityTTarget), nil, identityTPeerExact)
	peers.fullRound()
	quorum := f.resolve(identityTTarget)
	if f.launch != nil {
		return errors.Join(f.wantLaunchUnavailable("RR9", "zero peers", zero), repeated,
			f.wantLaunchUnavailable("RR9", "one node with only its own origin", lone),
			f.wantLaunchUnavailable("RR9", "revoked binding without independent peers", revokedAlone),
			f.wantLaunchUnavailable("RR9", "only one independent peer", selfAndPeer),
			f.wantLaunchUnavailable("RR9", "two production peers", quorum),
			f.launchAdmit(2, identityTTarget, "RR9"),
			f.launchAdmit(3, "revoked-alone", "RR9"))
	}
	allowed := func(got identityTResolveResult) bool {
		return !f.inProcess || got.reason == "sync_stale" || got.reason == "insufficient_peers"
	}
	return errors.Join(identityTWant("RR9", "zero peers", zero, identityTUnavailable),
		faultCheckRule("RR9", "zero-peer reason does not identify absent authority", allowed(zero)),
		identityTWant("RR9", "one node with only its own origin", lone, identityTUnavailable),
		faultCheckRule("RR9", "single-node reason does not identify absent authority", allowed(lone)),
		identityTWant("RR9", "revoked binding without independent peers", revokedAlone, identityTUnavailable),
		identityTWant("RR9", "only one independent peer", selfAndPeer, identityTUnavailable),
		faultCheckRule("RR9", "self origin was included in confirmation", selfExcluded),
		identityTWant("RR9", "independent peer quorum confirms absence", quorum, identityTNotFound),
		peers.confirmedSince(0))
}

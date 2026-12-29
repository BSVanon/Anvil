package main

import (
	"errors"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// The launch arms run the same scenarios on both entry points, with extra
// funding slots for the same-selector recoveries that exercise cache behavior.
var identityTLaunchSlots = map[string]int{
	"RT-18": 2, "RT-19": 2, "RT-20": 2, "RT-21": 2, "RT-22": 2, "RT-23": 1,
	"RT-24": 67, "RT-25": 1, "RT-26": 7, "RT-27": 2, "RT-28": 2, "RT-29": 3,
}

// Register the launch resolver for a case independently of its simulated
// peer-confirmation arm. The same production adapter can serve several cases.
var identityTLaunchInProcessResolve = map[string]identityTResolveFactory{}

type identityTLaunchChecks struct {
	syncing      atomic.Bool
	peerRequests atomic.Uint64
}

func (c *identityTLaunchChecks) observePeer(r *http.Request) {
	if c.syncing.Load() && (r.URL.Path == "/requestSyncResponse" || r.URL.Path == "/requestForeignGASPNode") {
		return
	}
	c.peerRequests.Add(1)
}

func (c *identityTLaunchChecks) noPeerRequests(rules ...string) error {
	var result error
	for _, rule := range rules {
		result = errors.Join(result, faultCheckRule(rule, "launch resolve contacted a peer", c.peerRequests.Load() == 0))
	}
	return result
}

func (f *identityTResolveFixture) wantNegative(rule, label string, got identityTResolveResult, future identityTOutcome) error {
	if f.launch != nil {
		return f.wantLaunchUnavailable(rule, label, got)
	}
	return identityTWant(rule, label, got, future)
}

func (f *identityTResolveFixture) wantLaunchUnavailable(rule, label string, got identityTResolveResult) error {
	outcome := identityTWant(rule, label, got, identityTUnavailable)
	if f.inProcess {
		return outcome
	}
	cache := got.header.Values("Cache-Control")
	return errors.Join(outcome,
		faultCheckRule(rule, label+" did not return HTTP 503", got.status == http.StatusServiceUnavailable),
		faultCheckRule(rule, label+" did not return Cache-Control: no-store", len(cache) == 1 && cache[0] == "no-store"))
}

func (f *identityTResolveFixture) launchFound(handle string, tx *transaction.Transaction, rules ...string) error {
	got := f.resolve(handle)
	var result error
	for _, rule := range rules {
		result = errors.Join(result, f.wantFound(rule, "first resolve after "+handle+" became available", got, tx))
	}
	return result
}

func (f *identityTResolveFixture) launchAdmit(slot uint32, handle string, rules ...string) error {
	return f.launchFound(handle, f.admit(slot, handle, identityTDomain, false, false), rules...)
}

func (f *identityTResolveFixture) observeCandidateReads(handles ...string) func() int32 {
	var reads atomic.Int32
	f.candidateReadFault = func(q identityTResolveRequest) error {
		if slices.Contains(handles, q.handle) && q.domain == identityTDomain && q.certifier == f.certifierID() {
			reads.Add(1)
		}
		return nil
	}
	return reads.Load
}

func (f *identityTResolveFixture) launchMissAgain(handle, label string, reads func() int32) error {
	before := reads()
	got := f.resolve(handle)
	return errors.Join(f.wantLaunchUnavailable("RR9", label, got),
		faultCheckRule("RR9", label+" skipped the candidate read", reads() > before))
}

// Launch holds the local decision at the same publication seam. There are
// no peer replies to classify before the change is allowed to proceed.
func identityTLaunchHold() error { return nil }

func identityTRunLaunchCase(t *testing.T, tc identityTResolveCase, subject string, slots int) error {
	var factory identityTResolveFactory
	if subject == identityTLaunchProcess {
		factory = identityTLaunchInProcessResolve[tc.id]
		if factory == nil {
			return identityTMissingSeam("launch in-process resolver", tc.rules)
		}
	} else if identityT3_1dRoute == nil {
		return identityTMissingSeam("3.1d route adapter", tc.rules)
	}

	f := newIdentityTResolveFixture(t, factory, slots)
	f.launch = &identityTLaunchChecks{}
	if subject == identityTLaunchHTTP {
		f.routeSeams, f.subjectAPI = identityT3_1dRoute, nil
	}
	result := tc.run(f)
	control := f.control(tc.rules...)
	return errors.Join(result, control, f.launch.noPeerRequests(tc.rules...))
}

func identityTLaunchCacheControl(f *identityTResolveFixture, peers *identityTResolvePeers, offset *atomic.Int64) error {
	const miss = "cache-miss"
	reads := f.observeCandidateReads(miss, identityTTarget)
	before := f.resolve(miss)
	repeated := f.launchMissAgain(miss, "miss within former cache lifetime", reads)
	offset.Add(int64(identityTNegativeTTL + time.Second))
	expired := f.resolve(miss)
	var rotation error
	if f.rotateAnchor == nil {
		rotation = identityTMissingSeam("anchor rotation", []string{"RR9"})
	} else {
		f.rotateAnchor()
		rotation = f.wantLaunchUnavailable("RR9", "miss after anchor rotation", f.resolve(miss))
	}

	peers.expect(f.query(identityTTarget), nil, identityTPeerDeferred)
	first := f.resolve(identityTTarget)
	second := f.launchMissAgain(identityTTarget, "second request without authority", reads)
	return errors.Join(
		f.wantLaunchUnavailable("RR9", "initial miss", before),
		repeated,
		f.wantLaunchUnavailable("RR9", "miss after former cache lifetime", expired),
		rotation,
		f.wantLaunchUnavailable("RR9", "first request without authority", first),
		second,
		f.launchAdmit(1, miss, "RR9"),
		f.launchAdmit(2, identityTTarget, "RR9"))
}

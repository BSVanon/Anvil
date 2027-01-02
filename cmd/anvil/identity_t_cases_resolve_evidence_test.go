package main

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

// 3.1b wires check into the typed unspent evidence for point (two agreeing
// providers), now into the resolver clock, and valueSelected at work selection
// after the value request has joined shared work or started its own. The
// evidence hold runs outside mutation locks and the adapter honors cancellation.
type identityT3_1bFreshEvidence struct {
	point         string
	now           func() time.Time
	check         func(ctx context.Context, fresh bool) (time.Time, error)
	valueSelected func(identityTResolveRequest)
}

func identityTFreshCallers(f *identityTResolveFixture) error {
	admitted := f.admit(1, identityTTarget, identityTDomain, false, false)
	display, value := f.query(identityTTarget), f.query(identityTTarget)
	display.maxRevocationAge = 300 * time.Second
	value.maxRevocationAge, value.value = 60*time.Second, true
	if !f.inProcess {
		// §3.1d supplies display purpose for every public request.
		return errors.Join(f.wantFound("RR11", "first display request", f.resolve(identityTTarget), admitted),
			f.wantFound("RR11", "second display request", f.resolve(identityTTarget), admitted))
	}

	now := time.Now()
	stale, freshAt := now.Add(-70*time.Second), now.Add(-7*time.Second)
	cachedWalk, valueSelected, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	ctx, cancel := context.WithTimeout(f.t.Context(), identityTHoldTimeout)
	var calls sync.WaitGroup
	defer func() {
		cancel()
		unblock()
		calls.Wait()
	}()
	var cacheOffered, valueEntered atomic.Bool
	var freshWalks atomic.Int32
	f.freshEvidence = &identityT3_1bFreshEvidence{
		point: identityTPoint(f.funding, 2).String(),
		now:   func() time.Time { return now },
		check: func(callCtx context.Context, fresh bool) (time.Time, error) {
			if fresh {
				freshWalks.Add(1)
				return freshAt, nil
			}
			if cacheOffered.CompareAndSwap(false, true) {
				close(cachedWalk)
				select {
				case <-release:
				case <-callCtx.Done():
					return time.Time{}, callCtx.Err()
				case <-ctx.Done():
					return time.Time{}, ctx.Err()
				}
			}
			return stale, nil
		},
		valueSelected: func(q identityTResolveRequest) {
			if q.value && q.handle == identityTTarget && valueEntered.CompareAndSwap(false, true) {
				close(valueSelected)
			}
		},
	}
	api := f.resolver()
	displayDone, valueDone := make(chan identityTResolveResult, 1), make(chan identityTResolveResult, 1)
	calls.Go(func() { displayDone <- api.resolve(ctx, display) })
	select {
	case <-cachedWalk:
	case <-displayDone:
		if ctx.Err() != nil {
			return identityTWaitFailure(ctx, "3.1b stale evidence seam was not reached")
		}
		return faultCheckRule("RR11", "display returned before the stale evidence offer", false)
	case <-ctx.Done():
		return identityTWaitFailure(ctx, "3.1b stale evidence seam was not reached")
	}
	calls.Go(func() { valueDone <- api.resolve(ctx, value) })
	select {
	case <-valueSelected:
	case <-displayDone:
		if ctx.Err() != nil {
			return identityTWaitFailure(ctx, "3.1b work selection barrier was not reached")
		}
		return faultCheckRule("RR11", "display returned before value selected shared or separate work", false)
	case <-ctx.Done():
		return identityTWaitFailure(ctx, "3.1b work selection barrier was not reached")
	}
	select {
	case <-displayDone:
		if ctx.Err() != nil {
			return identityTWaitFailure(ctx, "display hold expired during work selection")
		}
		return faultCheckRule("RR11", "display completed while its evidence was held", false)
	default:
	}
	unblock()

	var forDisplay, forValue identityTResolveResult
	select {
	case forDisplay = <-displayDone:
	case <-ctx.Done():
		return identityTWaitFailure(ctx, "held display call did not finish")
	}
	select {
	case forValue = <-valueDone:
	case <-ctx.Done():
		return identityTWaitFailure(ctx, "overlapping value call did not finish")
	}
	if ctx.Err() != nil {
		return identityTWaitFailure(ctx, "overlapping resolve calls did not finish within the hold deadline")
	}
	displayAge, valueAge := now.Sub(forDisplay.checkedAt), now.Sub(forValue.checkedAt)
	return errors.Join(f.wantFound("RR11", "display caller", forDisplay, admitted),
		f.wantFound("RR11", "value caller", forValue, admitted),
		faultCheckRule("RR11", "display evidence was outside its age bound", displayAge >= 0 && displayAge <= 300*time.Second),
		faultCheckRule("RR11", "value caller lacked fresh provider evidence", freshWalks.Load() > 0 && forValue.checkedAt.Equal(freshAt) && valueAge >= 0 && valueAge <= 60*time.Second))
}

// 3.1b's adapter injects confirmAuthority only in the core pair. This input
// authorizes a selector; the resolver still chooses Revoked, NotFound or
// Unavailable from its own evidence and rechecks.
func identityTTestAuthority(f *identityTResolveFixture, handles ...string) (witness, heldWitness func(rule, handle string) func() error, fullRound func()) {
	if !f.coreAuthority {
		p := newIdentityTResolvePeers(f)
		p.fullRound()
		if f.launch != nil {
			skip := func(string, string) func() error { return identityTLaunchHold }
			return skip, skip, p.fullRound
		}
		return func(rule, handle string) func() error {
				p.expect(f.query(handle), nil, identityTPeerExact)
				start := len(p.capture())
				return func() error {
					return faultCheckRule(rule, "real peer confirmation did not receive the exact query", p.exactQuorumSince(start))
				}
			}, func(rule, handle string) func() error {
				p.expect(f.query(handle), nil, identityTPeerExact)
				return p.observeConfirmedReplies(rule, handle)
			}, p.fullRound
	}
	visits := make(map[string]*atomic.Int32)
	for _, handle := range handles {
		visits[handle] = new(atomic.Int32)
	}
	f.confirmAuthority = func(_ context.Context, q identityTResolveRequest) bool {
		count := visits[q.handle]
		if count == nil || q.domain != identityTDomain || q.certifier != f.certifierID() {
			return false
		}
		count.Add(1)
		return true
	}
	witness = func(rule, handle string) func() error {
		count := visits[handle]
		start := count.Load()
		return func() error {
			return faultCheckRule(rule, "3.1b test authority was not consulted", count.Load() > start)
		}
	}
	return witness, witness, func() {}
}

func identityTRollbackResolve(f *identityTResolveFixture) error {
	authority, heldAuthority, fullRound := identityTTestAuthority(f, identityTTarget)
	f.admit(1, identityTTarget, identityTDomain, false, false)
	branch, _ := f.mineRevocation(1)
	witness := authority("RR10", identityTTarget)
	spend := f.observeSpend(1, branch)
	before := f.resolve(identityTTarget)
	positive := errors.Join(f.wantNegative("RR10", "revoked on original branch", before, identityTRevoked), witness(), spend.confirmed())
	sameBranch := f.observeSpend(1, branch)
	// Reopen to clear any cached negative while preserving branch evidence.
	f.restart()
	fullRound()
	witness = heldAuthority("RR9", identityTTarget)
	var usedOldBranch atomic.Bool
	f.spendDecisionBranch = func(used string) { usedOldBranch.Store(used == branch) }
	var fork identityTSpendWitness
	after, held := identityTRunHeld(f.t.Context(), f, "RR9", func() error {
		return errors.Join(witness(), sameBranch.retained(),
			faultCheckRule("RR10", "held decision did not use the original branch spend", usedOldBranch.Load()))
	}, func() {
		fork = f.observeSpend(1, branch)
		f.reorg(1, branch)
	})
	if held != nil {
		return errors.Join(positive, held)
	}
	forkRechecked, rechecked := fork.rechecked(), f.resolve(identityTTarget)
	result := errors.Join(positive, forkRechecked,
		f.wantNegative("RR10", "revocation after branch rollback", after, identityTUnavailable),
		f.wantNegative("RR9", "negative invalidated by new chain evidence", after, identityTUnavailable),
		f.wantNegative("RR10", "revocation rechecked at the new tip", rechecked, identityTUnavailable))
	if f.launch != nil {
		result = errors.Join(result, f.wantLaunchUnavailable("RR9", "original branch", before),
			f.launchAdmit(2, identityTTarget, "RR9", "RR10"))
	}
	return result
}

func identityTRestartRevocation(f *identityTResolveFixture) error {
	authority, _, fullRound := identityTTestAuthority(f, identityTTarget)
	f.admit(1, identityTTarget, identityTDomain, false, false)
	branch, _ := f.mineRevocation(1)
	witness := authority("RR10", identityTTarget)
	spend := f.observeSpend(1, branch)
	before := f.resolve(identityTTarget)
	positive := errors.Join(f.wantNegative("RR10", "revocation before restart", before, identityTRevoked), witness(), spend.confirmed())
	same := f.observeSpend(1, branch)
	f.restart()
	fullRound()
	hash, err := f.n.rt.headerStore.HashAtHeight(identityTSpendHeight)
	require.NoError(f.t, err)
	require.Equal(f.t, branch, hash.String())
	witness = authority("RR10", identityTTarget)
	sameBranch := f.resolve(identityTTarget)
	sameAuthority := errors.Join(witness(), same.retained())
	fork := f.observeSpend(1, branch)
	f.restartOnFork(1, branch)
	fullRound()
	otherBranch := f.resolve(identityTTarget)
	rechecked := fork.rechecked()
	var recovery error
	if f.launch != nil {
		recovery = f.launchAdmit(2, identityTTarget, "RR10")
	}
	return errors.Join(positive, sameAuthority, recovery,
		f.wantNegative("RR10", "revocation after restart on the same branch", sameBranch, identityTRevoked),
		f.wantNegative("RR10", "revocation after restart on a different branch", otherBranch, identityTUnavailable),
		rechecked)
}

func identityTOrphanRevocation(f *identityTResolveFixture) error {
	authority, _, _ := identityTTestAuthority(f, identityTTarget)
	f.admit(1, identityTTarget, identityTDomain, false, false)
	branch, _ := f.mineRevocation(1)
	witness := authority("RR10", identityTTarget)
	spend := f.observeSpend(1, branch)
	before := f.resolve(identityTTarget)
	visited := errors.Join(witness(), spend.confirmed())
	same := f.observeSpend(1, branch)
	sameBranch := f.resolve(identityTTarget)
	retained := same.retained()
	fork := f.observeSpend(1, branch)
	f.reorg(1, branch)
	rechecked := f.resolve(identityTTarget)
	unknown := fork.rechecked()
	var recovery error
	if f.launch != nil {
		recovery = f.launchAdmit(2, identityTTarget, "RR10")
	}
	return errors.Join(visited, recovery, retained, f.wantNegative("RR10", "confirmed revocation", before, identityTRevoked),
		f.wantNegative("RR10", "same-branch revocation", sameBranch, identityTRevoked),
		f.wantNegative("RR10", "unknown at reorganized tip", rechecked, identityTUnavailable),
		unknown)
}

func identityTProtectedResolve(f *identityTResolveFixture) error {
	authority, _, _ := identityTTestAuthority(f, "absent", identityTTarget)
	witness := authority("RR12", "absent")
	absent := f.resolve("absent")
	absentAuthority := witness()
	require.NoError(f.t, f.n.rt.anvilStore.InitializeProvenance(f.t.Context(), true))
	protected := identityTAdmitProtectedRows(f)
	identityTRequireProtectedRows(f, protected)
	callsBefore := len(f.spendCalls())
	witness = authority("RR12", identityTTarget)
	got := f.resolve(identityTTarget)
	result := errors.Join(absentAuthority, witness(),
		f.wantNegative("RR12", "authoritative absent control", absent, identityTNotFound),
		f.wantNegative("RR12", "protected-only overflow", got, identityTNotFound),
		faultCheckRule("RR12", "protected rows changed the negative or reached the spend provider",
			got.reason == absent.reason && len(f.spendCalls()) == callsBefore))
	if !f.inProcess {
		result = errors.Join(result, faultCheckRule("RR12", "protected rows changed the HTTP error",
			got.status == absent.status && got.errorCode == absent.errorCode &&
				got.errorMessage == absent.errorMessage && reflect.DeepEqual(got.header, absent.header)))
	}
	if f.launch != nil {
		ctx := f.t.Context()
		public := provenance.WithIngress(ctx, provenance.IngressPublic)
		candidate := f.admitFrom(public, 66, identityTTarget, identityTDomain, false)
		control := f.admitFrom(public, 67, "absent", identityTDomain, false)
		identityTRequireProtectedRows(f, protected)
		requester := provenance.WithRequester(ctx, provenance.RequesterPublic)
		require.True(f.t, identityTVisible(f, requester, identityTPoint(candidate, 0)))
		require.True(f.t, identityTVisible(f, requester, identityTPoint(control, 0)))
		result = errors.Join(result, f.launchFound(identityTTarget, candidate, "RR12"), f.launchFound("absent", control, "RR12"))
	}
	return result
}

func identityTAdmitProtectedRows(f *identityTResolveFixture) []transaction.Outpoint {
	rows := make([]transaction.Outpoint, 0, 65)
	for slot := uint32(1); slot <= 65; slot++ {
		rows = append(rows, identityTPoint(f.admit(slot, identityTTarget, identityTDomain, true, false), 0))
	}
	return rows
}

func identityTRequireProtectedRows(f *identityTResolveFixture, rows []transaction.Outpoint) {
	t := f.t
	t.Helper()
	member := provenance.WithRequester(t.Context(), provenance.RequesterMember)
	public := provenance.WithRequester(t.Context(), provenance.RequesterPublic)
	for _, point := range rows {
		require.True(t, identityTVisible(f, member, point))
		require.False(t, identityTVisible(f, public, point))
	}
}

func identityTUnreadableCandidate(f *identityTResolveFixture) error {
	peers := newIdentityTResolvePeers(f)
	tx := f.admit(1, identityTTarget, identityTDomain, false, false)
	point := identityTPoint(tx, 0)
	var enabled, hit, enumEnabled, enumHit atomic.Bool
	f.candidateReadFault = func(q identityTResolveRequest) error {
		if enumEnabled.Load() && q.handle == identityTTarget {
			enumHit.Store(true)
			return syscall.EIO
		}
		return nil
	}
	beforeFind := func(p *transaction.Outpoint) error {
		if enabled.Load() && p != nil && *p == point {
			hit.Store(true)
			return syscall.EIO
		}
		return nil
	}
	f.n.configure = func(rt *nodeRuntime) {
		rt.v3Eng.Storage = identityTStorage{Storage: rt.anvilStore, beforeFind: beforeFind}
	}
	f.restart()
	peers.fullRound()
	healthy := f.resolve(identityTTarget)
	var healthyControl error
	if f.launch != nil {
		healthyControl = f.wantFound("RR6", "candidate before read faults", healthy, tx)
	} else {
		healthyControl = identityTWant("RR6", "candidate before read faults", healthy, identityTFound)
	}
	enabled.Store(true)
	got := f.resolve(identityTTarget)
	enabled.Store(false)
	var recovery error
	if f.launch != nil {
		recovery = f.launchFound(identityTTarget, tx, "RR6", "RR9")
	}
	enumEnabled.Store(true)
	enumeration := f.resolve(identityTTarget)
	enumEnabled.Store(false)
	visible := f.resolve(identityTTarget)
	if f.launch != nil {
		recovery = errors.Join(recovery, f.wantFound("RR9", "first resolve after enumeration recovers", visible, tx))
	}
	return errors.Join(recovery, healthyControl,
		f.missing("RR6", "candidate enumeration fault", enumeration, "store_error"),
		faultCheckRule("RR6", "3.1b candidate enumeration fault was not encountered", enumHit.Load()),
		f.wantNegative("RR9", "unreadable enumeration is not definitive", enumeration, identityTUnavailable),
		f.missing("RR6", "candidate read fault", got, "store_error"),
		faultCheckRule("RR6", "resolve did not encounter the candidate read fault",
			hit.Load()),
		f.wantNegative("RR9", "unreadable candidate is not definitive", got, identityTUnavailable),
		identityTWant("RR6", "candidate visible once the read fault clears", visible, identityTFound))
}

func identityTVisible(f *identityTResolveFixture, ctx context.Context, point transaction.Outpoint) bool {
	f.t.Helper()
	topic := identityTTopic
	out, err := f.n.rt.v3Eng.Storage.FindOutput(ctx, &point, &topic, nil, false)
	if errors.Is(err, engine.ErrNotFound) {
		return false
	}
	require.NoError(f.t, err)
	return out != nil && !out.Spent
}

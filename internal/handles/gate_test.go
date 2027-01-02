package handles

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/stretchr/testify/require"
)

type gateFixture struct {
	t         *testing.T
	gate      returnGate
	work      *resolveWork
	view      decisionView
	tip       headers.TipRef
	now       time.Time
	epoch     uint64
	ready     bool
	holds     int
	claims    int
	reruns    int
	owed      int // protected completions that still block readiness
	protected int
	trace     []string
	readLimit int
	readFault string
	onHold    func()
	onClaim   func(int)
	onFault   func()
	onFresh   func()
}

func newGateFixture(t *testing.T) *gateFixture {
	f := &gateFixture{
		t: t, work: newResolveWork(), now: time.Now(), ready: true,
		tip: headers.TipRef{Height: 11, Gen: headers.Generation{Boot: 1}},
		view: decisionView{
			candidates: CandidateView{Rows: []CandidateRow{{Subject: "A"}}},
			advert:     AdvertChoice{Host: "https://messages.example.net"}, identitySeq: 1, messageBoxSeq: 1,
		},
	}
	f.gate = returnGate{
		headers: f, snapshots: f, now: func() time.Time { return f.now },
		beforeReturn: func(context.Context) error {
			f.holds++
			if f.onHold != nil {
				f.onHold()
			}
			return f.read("hold")
		},
	}
	return f
}

func (f *gateFixture) read(step string) error {
	f.trace = append(f.trace, step)
	if f.readLimit != 0 && len(f.trace) > f.readLimit {
		f.t.Errorf("unexpected read after T2: %s", step)
	}
	if f.readFault == step {
		if f.onFault != nil {
			f.onFault()
		}
		return errors.New("injected read failure")
	}
	return nil
}

func (f *gateFixture) TipRef() (headers.TipRef, error) { return f.tip, f.read("tip") }

func (f *gateFixture) GetSnapshot() (DecisionSnapshot, error) {
	if err := f.read("snapshot"); err != nil {
		return nil, err
	}
	return gateSnapshot{owner: f, view: f.view}, nil
}

type gateSnapshot struct {
	owner *gateFixture
	view  decisionView
}

func (s gateSnapshot) Candidates(ctx context.Context, _ Request) (CandidateView, error) {
	if err := ctx.Err(); err != nil {
		return CandidateView{}, err
	}
	if !provenance.IsPublicRequest(ctx) {
		s.owner.t.Error("candidate read lacks public requester")
	}
	return s.view.candidates, s.owner.read("candidates")
}

func (s gateSnapshot) SelectAdvert(ctx context.Context, _ string) (AdvertChoice, error) {
	if !provenance.IsPublicRequest(ctx) {
		s.owner.t.Error("advert read lacks public requester")
	}
	return s.view.advert, s.owner.read("advert")
}

func (s gateSnapshot) PublicAdmissionSeq(topic string) (uint64, error) {
	switch topic {
	case topics.IdentityTopicName:
		return s.view.identitySeq, s.owner.read("identitySeq")
	case topics.MessageBoxTopicName:
		return s.view.messageBoxSeq, s.owner.read("messageBoxSeq")
	default:
		s.owner.t.Errorf("unexpected topic %q", topic)
		return 0, errors.New("unexpected topic")
	}
}

func (s gateSnapshot) Release() { _ = s.owner.read("release") }

func (f *gateFixture) admitB(derive, protected bool) {
	if protected {
		f.protected++
		f.owed++
		return
	}
	f.view.identitySeq++
	if derive {
		f.deriveB()
	}
}
func (f *gateFixture) deriveB() {
	f.view.candidates.Rows = []CandidateRow{{Subject: "B"}, {Subject: "A"}}
}
func (f *gateFixture) markDirty() {
	f.epoch++
	f.ready = false
}
func (f *gateFixture) draft() Result {
	epoch := f.epoch
	stamp := &decisionStamp{
		claim: func() bool {
			f.claims++
			_ = f.read("claim")
			if f.onClaim != nil {
				f.onClaim(f.claims)
			}
			return f.ready && f.owed == 0 && f.epoch == epoch
		},
		tip: f.tip, view: f.view, advertSubject: "A",
		winner: revocationFact{kind: revocationUnspent, tip: f.tip, checkedAt: f.now},
	}
	if len(f.view.candidates.Rows) > 1 {
		return Result{Outcome: OutcomeUnavailable, Reason: ReasonAmbiguousBinding, stamp: stamp}
	}
	return Result{Outcome: OutcomeFound, Binding: &Binding{IdentityKey: "A"}, stamp: stamp}
}

func (f *gateFixture) fresh() Result {
	f.reruns++
	if len(f.work.waiters) == 0 {
		f.t.Error("rerun lost its waiter permit")
	}
	if f.onFresh != nil {
		f.onFresh()
	}
	if !f.ready || f.owed != 0 {
		return unavailable(ReasonNotReady)
	}
	return f.draft()
}

func (f *gateFixture) run(ctx context.Context, draft Result, fresh func() Result) Result {
	f.t.Helper()
	release, reason := f.work.acquireWaiter()
	require.Empty(f.t, reason)
	defer release()
	flight, reason := f.work.joinDecision(Request{}, time.Second, func() Result { return draft })
	require.Empty(f.t, reason)
	return f.gate.await(ctx, f.work, Request{}, time.Second, flight, fresh)
}

func TestReturnGateB3PublicAdmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(*gateFixture)
		during func(*gateFixture)
		reason Reason
		reruns int
	}{
		{"a_competing_public_row", nil, func(f *gateFixture) { f.admitB(true, false) }, ReasonAmbiguousBinding, 1},
		{"a2_only_identity_sequence_moves", nil, func(f *gateFixture) {
			f.admitB(false, false)
			f.onFresh = f.deriveB
		}, ReasonAmbiguousBinding, 1},
		{"a2_only_messagebox_sequence_moves", nil, func(f *gateFixture) {
			f.view.messageBoxSeq++
			f.onFresh = f.deriveB
		}, ReasonAmbiguousBinding, 1},
		{"a3_derived_row_catches_up", func(f *gateFixture) { f.admitB(false, false); f.ready = false },
			func(f *gateFixture) { f.deriveB(); f.ready = true }, ReasonAmbiguousBinding, 1},
		{"a3_readiness_still_owed", func(f *gateFixture) { f.admitB(false, false); f.ready = false }, nil, ReasonNotReady, 1},
		{"a4_protected_insert_held", nil, func(f *gateFixture) { f.admitB(true, true) }, ReasonNotReady, 1},
		{"a4_protected_insert_settled", nil, func(f *gateFixture) {
			f.admitB(true, true)
			f.owed-- // completion settles before ok1
		}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFixture(t)
			if tc.before != nil {
				tc.before(f)
			}
			draft := f.draft()
			f.onHold = func() {
				if f.holds == 1 && tc.during != nil {
					tc.during(f)
				}
			}
			got := f.run(t.Context(), draft, f.fresh)
			require.Equal(t, tc.reason, got.Reason)
			require.Equal(t, tc.reruns, f.reruns)
			if tc.name == "a4_protected_insert_held" || tc.name == "a4_protected_insert_settled" {
				require.Equal(t, 1, f.protected)
				require.Equal(t, draft.stamp.view, f.view)
			}
			if tc.reason == "" {
				require.Equal(t, OutcomeFound, got.Outcome)
			} else {
				require.Equal(t, OutcomeUnavailable, got.Outcome)
			}
		})
	}
}

func TestReturnGateB3ReadinessAndChain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*gateFixture)
		claim  int
		reason Reason
	}{
		{"b_dirty_before_ok1", (*gateFixture).markDirty, 1, ReasonNotReady},
		{"b_dirty_before_ok2", (*gateFixture).markDirty, 2, ReasonNotReady},
		{"c_reorg_during_ok1", func(f *gateFixture) { f.tip.Hash[0]++; f.tip.Gen.N++ }, 1, ReasonEvidenceChanged},
		{"c_reorg_during_ok2", func(f *gateFixture) { f.tip.Hash[0]++; f.tip.Gen.N++ }, 2, ReasonEvidenceChanged},
		{"c_aba_during_gate", func(f *gateFixture) {
			x := f.tip.Hash
			f.tip.Hash[0]++
			f.tip.Gen.N++
			f.tip.Hash = x
			f.tip.Gen.N++
		}, 2, ReasonEvidenceChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFixture(t)
			f.onClaim = func(n int) {
				if n == tc.claim || n == tc.claim+2 {
					tc.change(f)
				}
			}
			got := f.run(t.Context(), f.draft(), f.fresh)
			require.Equal(t, tc.reason, got.Reason)
			require.Equal(t, 1, f.reruns)
		})
	}
}

func TestReturnGateB3CancellationAndAge(t *testing.T) {
	t.Run("d_cancel_during_claim", func(t *testing.T) {
		f := newGateFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.onClaim = func(int) { cancel(); f.tip.Gen.N++ }
		require.Equal(t, ReasonTimeout, f.run(ctx, f.draft(), f.fresh).Reason)
		require.Zero(t, f.reruns)
	})
	for _, tc := range []struct {
		name    string
		expired revocationKind
		change  time.Duration
		want    Reason
	}{
		{"e_winner_ages_during_reads", revocationUnspent, 2 * time.Second, ReasonRevocationUnknown},
		{"e_tip_revocation_ages", revocationTipSpend, time.Nanosecond, ReasonRevocationUnknown},
		{"e_winner_future_dated", revocationUnspent, -time.Nanosecond, ReasonRevocationUnknown},
		{"e_block_revocation_does_not_expire", revocationBlockSpend, time.Nanosecond, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFixture(t)
			draft := func() Result {
				d := f.draft()
				d.stamp.facts = []revocationFact{{kind: tc.expired, checkedAt: f.now.Add(-time.Second), tip: f.tip}}
				return d
			}
			f.onClaim = func(n int) {
				if n%2 == 0 {
					f.now = f.now.Add(tc.change)
				}
			}
			got := f.run(t.Context(), draft(), func() Result {
				f.reruns++
				return draft()
			})
			require.Equal(t, tc.want, got.Reason)
			if tc.want == "" {
				require.Equal(t, OutcomeFound, got.Outcome)
				require.Zero(t, f.reruns)
			} else {
				require.Equal(t, 1, f.reruns)
			}
		})
	}
}

func TestReturnGateB3ReadOrderAndLinearization(t *testing.T) {
	want := []string{"hold", "tip", "claim", "snapshot", "candidates", "advert", "identitySeq", "messageBoxSeq", "release", "claim", "tip"}
	for _, lateCommit := range []bool{false, true} {
		t.Run(map[bool]string{false: "f_no_reads_after_compare", true: "g_commit_after_snap2"}[lateCommit], func(t *testing.T) {
			f := newGateFixture(t)
			f.readLimit = len(want)
			if lateCommit {
				f.onClaim = func(n int) {
					if n == 2 {
						f.admitB(true, false)
					}
				}
			}
			got := f.run(t.Context(), f.draft(), f.fresh)
			require.Equal(t, OutcomeFound, got.Outcome)
			require.Equal(t, "A", got.Binding.IdentityKey)
			require.Zero(t, f.reruns)
			require.Equal(t, want, f.trace)
		})
	}
}

func TestReturnGateB3ErrorsAndNegative(t *testing.T) {
	for _, step := range []string{"hold", "tip", "snapshot", "candidates", "advert", "identitySeq", "messageBoxSeq"} {
		t.Run(step, func(t *testing.T) {
			f := newGateFixture(t)
			f.readFault = step
			want := ReasonStoreError
			if step == "hold" {
				want = ReasonTimeout
			}
			require.Equal(t, want, f.run(t.Context(), f.draft(), f.fresh).Reason)
			require.Zero(t, f.reruns)
		})
	}
	t.Run("held_negative_checks_only_chain", func(t *testing.T) {
		f := newGateFixture(t)
		draft := f.draft()
		draft.Outcome, draft.Reason = OutcomeUnavailable, ReasonPeersUnconfirmed
		f.onHold = func() { f.admitB(true, false); f.markDirty() }
		require.Equal(t, ReasonPeersUnconfirmed, f.run(t.Context(), draft, f.fresh).Reason)
		require.Zero(t, f.reruns)
	})
	t.Run("held_negative_reorg_reruns", func(t *testing.T) {
		f := newGateFixture(t)
		draft := f.draft()
		draft.Outcome, draft.Reason = OutcomeUnavailable, ReasonPeersUnconfirmed
		f.onHold = func() { f.tip.Gen.N++ }
		require.Equal(t, ReasonEvidenceChanged, f.run(t.Context(), draft, f.fresh).Reason)
		require.Equal(t, 1, f.reruns)
	})
	t.Run("negative_without_facts_skips_gate", func(t *testing.T) {
		f := newGateFixture(t)
		require.Equal(t, ReasonNotReady, f.run(t.Context(), unavailable(ReasonNotReady), f.fresh).Reason)
		require.Empty(t, f.trace)
	})
}

func TestReturnGateB3EveryWaiter(t *testing.T) {
	f := newGateFixture(t)
	for range 2 {
		release, reason := f.work.acquireWaiter()
		require.Empty(t, reason)
		defer release()
	}
	draft := f.draft()
	draft.stamp.winner.checkedAt = f.now.Add(-time.Second)
	finish := make(chan struct{})
	first, reason := f.work.joinDecision(Request{}, time.Second, func() Result { <-finish; return draft })
	require.Empty(t, reason)
	joined, reason := f.work.joinDecision(Request{}, time.Second, func() Result {
		t.Error("follower started an independent decision")
		return Result{}
	})
	close(finish)
	require.Empty(t, reason)
	require.Same(t, first, joined)
	leader := f.gate.await(t.Context(), f.work, Request{}, time.Second, first, f.fresh)
	require.Equal(t, OutcomeFound, leader.Outcome)
	require.Nil(t, leader.stamp)
	f.now = f.now.Add(time.Nanosecond)
	follower := f.gate.await(t.Context(), f.work, Request{}, time.Second, joined, f.fresh)
	require.Equal(t, OutcomeFound, follower.Outcome)
	require.Equal(t, 1, f.reruns)
	require.Equal(t, 3, f.holds)
	require.Len(t, f.work.waiters, 2)
}

package handles

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestResolveC2(t *testing.T) {
	for _, name := range []string{"competitor", "revoked", "profile only", "D8 fault"} {
		t.Run(name, func(t *testing.T) {
			f := newResolveFixture(t)
			if name != "profile only" {
				f.row(2, 1, false, point(1))
			}
			b := f.row(3, 2, true, point(2))
			f.answer = func(key string, _ bool) scriptedWatchAnswer {
				if key == b && name == "revoked" {
					return f.e.spent()
				}
				return f.e.unspent()
			}
			switch name {
			case "competitor":
				f.resolve(ReasonAmbiguousBinding)
			case "revoked":
				found := f.resolve("")
				require.Equal(t, f.view.Rows[0].Subject, found.Binding.IdentityKey)
				require.NotEmpty(t, found.Binding.Certificate)
			case "profile only":
				f.resolve(ReasonCertificateProfile)
			case "D8 fault":
				f.start()
				f.r.encode = func(context.Context, certificates.VerifiableCertificate) ([]byte, error) {
					return nil, errors.New("injected encoding failure")
				}
				f.resolve(ReasonStoreError)
				require.Empty(t, f.calls)
			}
		})
	}
}

func TestResolveC3(t *testing.T) {
	for _, tc := range []struct {
		name   string
		same   bool
		mined  bool
		old    time.Duration
		want   Reason
		winner int
	}{
		{name: "same subject", same: true, winner: 1},
		{name: "two valid", want: ReasonAmbiguousBinding},
		{name: "unknown competitor", want: ReasonAmbiguousBinding},
		{name: "mined spend", mined: true, winner: 1},
		{name: "mempool 30s", old: 30 * time.Second, winner: 1},
		{name: "mempool 70s", old: 70 * time.Second, winner: 1},
		{name: "stale spend with unknown retry", old: 70 * time.Second, want: ReasonAmbiguousBinding},
		{name: "disputed wins precedence", mined: true, want: ReasonRevocationDisputed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResolveFixture(t)
			f.req.Purpose, f.mined = PurposeValue, tc.mined
			a := f.row(2, 1, false, point(1))
			subject := byte(3)
			if tc.same {
				subject = 2
			}
			b := f.row(subject, 2, false, point(2))
			disputed := tc.want == ReasonRevocationDisputed
			if disputed {
				f.e.header.MerkleRoot[0] ^= 1
				f.row(4, 3, true, point(3))
			}
			f.answer = func(key string, fresh bool) scriptedWatchAnswer {
				switch {
				case key == a && (tc.name == "two valid" || tc.name == "unknown competitor"):
					return f.e.unspent()
				case key == a && fresh && disputed:
					return f.e.unspent()
				case key == a && fresh && tc.want == ReasonAmbiguousBinding && tc.old != 0:
					return scriptedWatchAnswer{}
				case key == a:
					answer := f.e.spent()
					if !fresh && tc.old != 0 {
						answer.result.Chain.At = f.e.now.Add(-tc.old)
						answer.result.Cached = true
					}
					return answer
				case key == b && (tc.name == "unknown competitor" || disputed):
					return scriptedWatchAnswer{err: errors.New("provider returned 503")}
				default:
					return f.e.unspent()
				}
			}
			out := f.resolve(tc.want)
			if tc.want == "" {
				require.Equal(t, f.view.Rows[tc.winner].Outpoint.String(), out.Binding.CertificateOutpoint)
				require.Equal(t, &RevocationEvidence{CheckedAt: f.e.now.Add(-time.Second), Agreeing: 2, Fresh: true}, out.Evidence.Revocation)
				require.Equal(t, f.e.now, out.Evidence.DecidedAt)
			}
			wantCalls := []bool{false}
			if tc.old == 70*time.Second || disputed {
				wantCalls = append(wantCalls, true)
			}
			require.Equal(t, wantCalls, f.calls[a])
		})
	}
}

func TestResolveC6(t *testing.T) {
	f := newResolveFixture(t)
	f.req.MaxRevocationAge = time.Second
	key := f.row(2, 1, false, point(1))
	watching, finish, joined, release := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.answer = func(_ string, fresh bool) scriptedWatchAnswer {
		if fresh {
			return scriptedWatchAnswer{}
		}
		close(watching)
		<-finish
		return f.e.unspent()
	}
	f.selected = func(_ Request, wasJoined bool) {
		if wasJoined {
			close(joined)
			<-release
		}
	}
	f.start()
	call := func() <-chan Result {
		result := make(chan Result, 1)
		go func() {
			out, err := f.r.Resolve(t.Context(), f.req)
			if err != nil {
				t.Error(err)
			}
			result <- out
		}()
		return result
	}
	first := call()
	<-watching
	late := call()
	<-joined
	close(finish)
	require.Equal(t, OutcomeFound, (<-first).Outcome)
	f.offset.Store(int64(time.Nanosecond))
	close(release)
	require.Equal(t, unavailable(ReasonRevocationUnknown), <-late)
	require.Equal(t, []bool{false, true}, f.calls[key])
	require.EqualValues(t, 2, f.decisions.Load())
}

func TestResolveC7(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rev   transaction.Outpoint
		age   time.Duration
		value bool
		calls []bool
	}{
		{"sentinel", transaction.Outpoint{}, 0, false, nil},
		{"missing vout", point(1), 0, false, []bool{false}},
		{"value 50s", point(1), 50 * time.Second, true, []bool{false}},
		{"value 70s", point(1), 70 * time.Second, true, []bool{false, true}},
		{"display 70s", point(1), 70 * time.Second, false, []bool{false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResolveFixture(t)
			rev := f.row(2, 1, false, tc.rev)
			if tc.value {
				f.req.Purpose = PurposeValue
			}
			f.answer = func(_ string, fresh bool) scriptedWatchAnswer {
				if tc.age == 0 {
					return scriptedWatchAnswer{err: spendwatch.ErrNoSuchOutput}
				}
				out := f.e.unspent()
				const unspentTTL = 600 * time.Second
				if !fresh && tc.age <= unspentTTL {
					out.result.Chain.At = f.e.now.Add(-tc.age)
					out.result.Cached = true
				}
				return out
			}
			if tc.age == 0 {
				f.resolve(ReasonPeersUnconfirmed)
			} else {
				out := f.resolve("")
				require.Equal(t, len(tc.calls) == 2, out.Evidence.Revocation.Fresh)
			}
			require.Equal(t, tc.calls, f.calls[rev])
		})
	}
}

func TestResolveC9VisibleOverflow(t *testing.T) {
	f := newResolveFixture(t)
	f.view = CandidateView{Rows: make([]CandidateRow, 17)}
	f.resolve(ReasonCandidateOverflow)
	require.Empty(t, f.calls)
}

func TestResolveC10(t *testing.T) {
	for _, name := range []string{"not ready", "truncated", "fault", "none", "spent", "second"} {
		t.Run(name, func(t *testing.T) {
			f := newResolveFixture(t)
			f.row(2, 1, false, point(1))
			switch name {
			case "not ready":
				f.advert.NotReady = true
				f.resolve(ReasonNotReady)
			case "truncated":
				f.advert.Truncated = true
				f.resolve(ReasonNotReady)
			case "fault":
				f.advertErr = errors.New("injected advert index fault")
				f.resolve(ReasonStoreError)
			case "none":
				f.hosts = f.hosts[:1]
				f.resolve(ReasonNoMessageBox)
			default:
				f.beforeReturn = func(context.Context) error {
					f.hosts = nil
					if name == "second" {
						f.hosts = []string{"https://alternate.example.net/box"}
					}
					return nil
				}
				if name == "spent" {
					f.resolve(ReasonNoMessageBox)
				} else {
					f.hosts = append(f.hosts, "https://alternate.example.net/box")
					require.Equal(t, "https://alternate.example.net/box", f.resolve("").Binding.MessageBox)
				}
				require.EqualValues(t, 2, f.decisions.Load())
			}
		})
	}
}

func TestResolveC11(t *testing.T) {
	f := newResolveFixture(t)
	f.start()
	certifier := f.req.Certifier
	f.req.Certifier = ""
	_, err := f.r.Resolve(t.Context(), f.req)
	require.ErrorIs(t, err, ErrInvalidRequest)
	require.Zero(t, f.decisions.Load())
	f.req.Certifier = certifier
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := f.r.Resolve(ctx, f.req)
	require.NoError(t, err)
	require.Equal(t, unavailable(ReasonTimeout), out)
	require.Zero(t, f.decisions.Load())
	for range maxResolveWaiters {
		f.r.work.waiters <- struct{}{}
	}
	f.resolve(ReasonBusy)
	require.Zero(t, f.decisions.Load())

	t.Run("decision deadline", func(t *testing.T) {
		f := newResolveFixture(t)
		f.row(2, 1, false, point(1))
		f.answer = func(string, bool) scriptedWatchAnswer { return scriptedWatchAnswer{} }
		cfg := f.config()
		readFocus := cfg.ReadFocus
		var decisionCtx context.Context
		cfg.ReadFocus = func(ctx context.Context, snap DecisionSnapshot, topic string, op *transaction.Outpoint, opts storage.FocusOptions) (storage.Focus, error) {
			decisionCtx = ctx
			return readFocus(ctx, snap, topic, op, opts)
		}
		// Expire the decision while the reader is constructing an unknown fact.
		cfg.Hooks.Now = func() time.Time { <-decisionCtx.Done(); return f.e.now }
		var err error
		f.r, err = New(cfg)
		require.NoError(t, err)
		f.resolve(ReasonTimeout)
		require.EqualValues(t, 1, f.decisions.Load())
	})
}

func TestResolveC12(t *testing.T) {
	f := newResolveFixture(t)
	first := f.row(2, 1, false, point(1))
	second := f.row(2, 2, false, point(2))
	const n = 50
	var admissions, joins, gates atomic.Int32
	selected := make(chan struct{})
	f.selected = func(_ Request, joined bool) {
		if joined {
			joins.Add(1)
		}
		if admissions.Add(1) == n {
			close(selected)
		}
		<-selected
	}
	f.answer = func(string, bool) scriptedWatchAnswer {
		<-selected
		return f.e.unspent()
	}
	f.beforeReturn = func(context.Context) error { gates.Add(1); return nil }
	f.start()
	results := make(chan Result, n)
	for i := range n {
		go func() {
			req := f.req
			if i%2 == 0 {
				req.MaxRevocationAge = 300 * time.Second
			}
			result, err := f.r.Resolve(t.Context(), req)
			if err != nil {
				t.Error(err)
			}
			results <- result
		}()
	}
	for range n {
		result := <-results
		require.Equal(t, OutcomeFound, result.Outcome)
		require.Equal(t, first, result.Binding.RevocationOutpoint)
	}
	require.EqualValues(t, 1, f.decisions.Load())
	require.EqualValues(t, n-1, joins.Load())
	require.EqualValues(t, n, gates.Load())
	require.Equal(t, map[string][]bool{first: {false}, second: {false}}, f.calls)
}

func TestResolveC13(t *testing.T) {
	require.Equal(t, []Reason{
		"not_ready", "store_error", "candidate_overflow", "revocation_unknown", "revocation_disputed",
		"ambiguous_binding", "certificate_profile", "no_messagebox", "peers_unconfirmed", "evidence_changed", "busy", "timeout",
	}, []Reason{
		ReasonNotReady, ReasonStoreError, ReasonCandidateOverflow, ReasonRevocationUnknown, ReasonRevocationDisputed,
		ReasonAmbiguousBinding, ReasonCertificateProfile, ReasonNoMessageBox, ReasonPeersUnconfirmed, ReasonEvidenceChanged, ReasonBusy, ReasonTimeout,
	})
	for _, tc := range []struct {
		view  CandidateView
		err   error
		ready bool
		want  Reason
	}{
		{err: sidecar.ErrLookupUnavailable, ready: true, want: ReasonNotReady},
		{err: errors.New("injected storage fault"), ready: true, want: ReasonStoreError},
		{view: CandidateView{Incomplete: true}, ready: true, want: ReasonStoreError},
		{view: CandidateView{Truncated: true}, ready: true, want: ReasonNotReady},
		{want: ReasonNotReady},
	} {
		t.Run(string(tc.want), func(t *testing.T) {
			f := newResolveFixture(t)
			f.view, f.candidateErr, f.ready = tc.view, tc.err, tc.ready
			f.resolve(tc.want)
			require.Empty(t, f.calls)
		})
	}
}

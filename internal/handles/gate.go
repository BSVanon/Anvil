package handles

import (
	"context"
	"slices"
	"time"

	"github.com/BSVanon/Anvil/internal/flightgroup"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type returnHeaders interface {
	TipRef() (headers.TipRef, error)
}

type snapshotSource interface {
	GetSnapshot() (DecisionSnapshot, error)
}

// DecisionSnapshot supplies the resolver's public reads from one pinned view.
type DecisionSnapshot interface {
	Candidates(context.Context, Request) (CandidateView, error)
	// SelectAdvert applies SelectMessageBoxHost in index order to the public
	// page with limits of 32 visible, 256 hidden, and 1,024 private rows.
	SelectAdvert(context.Context, string) (AdvertChoice, error)
	PublicAdmissionSeq(string) (uint64, error)
	Release()
}

// CandidateRow is a visible entry in the exact-handle index.
type CandidateRow struct {
	Outpoint   transaction.Outpoint
	Subject    string
	AdmittedAt int64
}

// CandidateView carries the visible rows and the index scan flags.
type CandidateView struct {
	Rows                            []CandidateRow // newest first
	Overflow, Incomplete, Truncated bool
}

// AdvertChoice records the selected public advert and its scan status.
type AdvertChoice struct {
	Outpoint            transaction.Outpoint
	Host                string
	NotReady, Truncated bool
}

type decisionView struct {
	candidates    CandidateView
	advert        AdvertChoice
	identitySeq   uint64
	messageBoxSeq uint64
}

func (v decisionView) equal(other decisionView) bool {
	a, b := v.candidates, other.candidates
	return a.Overflow == b.Overflow && a.Incomplete == b.Incomplete && a.Truncated == b.Truncated &&
		slices.Equal(a.Rows, b.Rows) && v.advert == other.advert &&
		v.identitySeq == other.identitySeq && v.messageBoxSeq == other.messageBoxSeq
}

type entryStamp struct {
	seq     uint64
	changed bool // An own eviction observed a different live version.
}

// A decision publishes its stamp immutably to the flight. Only decisions with
// revocation evidence have a stamp. The winning unspent fact is kept separate
// from the other facts so only its age and the age of tip spends can expire Found.
type decisionStamp struct {
	claim         func() bool
	tip           headers.TipRef
	view          decisionView
	advertSubject string
	entrySeqs     map[string]entryStamp // expected versions after this decision's writes
	winner        revocationFact
	facts         []revocationFact
}

type returnGate struct {
	headers      returnHeaders
	snapshots    snapshotSource
	beforeReturn func(context.Context) error
	now          func() time.Time
	store        *RevocationStore
}

// readDecisionView can also read the inputs to the stamp on snap1. An empty
// subject means the decision did not reach advert selection.
func readDecisionView(ctx context.Context, snap DecisionSnapshot, req Request, subject string) (decisionView, Reason) {
	ctx = provenance.WithRequester(ctx, provenance.RequesterPublic)
	var view decisionView
	var err error
	if view.candidates, err = snap.Candidates(ctx, req); err != nil {
		return decisionView{}, readErrorReason(ctx)
	}
	if subject != "" {
		if view.advert, err = snap.SelectAdvert(ctx, subject); err != nil {
			return decisionView{}, readErrorReason(ctx)
		}
	}
	if reason := view.readSequences(ctx, snap); reason != "" {
		return decisionView{}, reason
	}
	return view, ""
}

func (v *decisionView) readSequences(ctx context.Context, snap DecisionSnapshot) Reason {
	var err error
	if v.identitySeq, err = snap.PublicAdmissionSeq(topics.IdentityTopicName); err != nil {
		return readErrorReason(ctx)
	}
	if v.messageBoxSeq, err = snap.PublicAdmissionSeq(topics.MessageBoxTopicName); err != nil {
		return readErrorReason(ctx)
	}
	return ""
}

func (g returnGate) readView(ctx context.Context, req Request, stamp *decisionStamp, found bool) (decisionView, bool, Reason) {
	snap, err := g.snapshots.GetSnapshot()
	if err != nil {
		return decisionView{}, false, readErrorReason(ctx)
	}
	// readDecisionView classifies failed reads before the deferred release.
	defer snap.Release()
	view, reason := readDecisionView(ctx, snap, req, stamp.advertSubject)
	if reason != "" || !found || len(stamp.entrySeqs) == 0 {
		return view, true, reason
	}
	reader, ok := snap.(RevocationSnapshot)
	if !ok {
		return view, false, readErrorReason(ctx)
	}
	for key, expected := range stamp.entrySeqs {
		entry, err := readRevEntry(reader, g.store.prefix, key)
		if err != nil {
			return view, false, readErrorReason(ctx)
		}
		if expected.changed || entry.Seq != expected.seq {
			return view, false, ""
		}
	}
	return view, true, ""
}

// await is called by every waiter, including the one that created the flight.
// The caller already holds its waiter permit. decideFresh builds a fresh
// decision under its own deadline, as for the initial decision.
func (g returnGate) await(ctx context.Context, work *resolveWork, req Request, age time.Duration, flight *flightgroup.Flight[Result], decideFresh func() Result) Result {
	for attempt := 0; ; attempt++ {
		result, ok := flight.Wait(ctx)
		if !ok {
			return unavailable(ReasonTimeout)
		}
		reason, rerun := g.check(ctx, req, age, result)
		if reason == "" {
			result.stamp = nil
			return result
		}
		if !rerun || attempt != 0 {
			return unavailable(reason)
		}
		if ctx.Err() != nil {
			return unavailable(ReasonTimeout)
		}
		flight, reason = work.startDecision(ctx, req, age, true, decideFresh)
		if reason != "" {
			return unavailable(reason)
		}
	}
}

func (g returnGate) check(ctx context.Context, req Request, age time.Duration, result Result) (Reason, bool) {
	stamp := result.stamp
	found := result.Outcome == OutcomeFound
	if stamp == nil {
		if ctx.Err() != nil {
			return ReasonTimeout, false
		}
		if found {
			return ReasonStoreError, false
		}
		return "", false
	}
	if g.beforeReturn != nil && g.beforeReturn(ctx) != nil {
		return ReasonTimeout, false
	}
	t1, err := g.headers.TipRef()
	if err != nil {
		return readErrorReason(ctx), false
	}
	ok1 := stamp.claim()
	view, entriesMatch, reason := g.readView(ctx, req, stamp, found)
	if reason != "" {
		return reason, false
	}
	ok2 := stamp.claim()
	t2, err := g.headers.TipRef()
	if err != nil {
		return readErrorReason(ctx), false
	}

	// Equal TipRefs fence both claims around snap2, the linearization point.
	// Only the local context and clock are consulted after this comparison.
	ready := ok1 && ok2
	matches := t1 == stamp.tip && t2 == stamp.tip && (!found || ready && entriesMatch && view.equal(stamp.view))
	if ctx.Err() != nil {
		return ReasonTimeout, false
	}
	if !matches {
		if !ready {
			return ReasonNotReady, true
		}
		return ReasonEvidenceChanged, true
	}
	if found && !stamp.withinAge(g.now(), age) {
		return ReasonRevocationUnknown, true
	}
	return "", false
}

func readErrorReason(ctx context.Context) Reason {
	if ctx.Err() != nil {
		return ReasonTimeout
	}
	return ReasonStoreError
}

func (s *decisionStamp) withinAge(now time.Time, age time.Duration) bool {
	if s.winner.kind != revocationUnspent || !withinRevocationAge(s.winner.checkedAt, now, age) {
		return false
	}
	for _, fact := range s.facts {
		if fact.kind == revocationTipSpend && !withinRevocationAge(fact.checkedAt, now, age) {
			return false
		}
	}
	return true
}

func unavailable(reason Reason) Result {
	return Result{Outcome: OutcomeUnavailable, Reason: reason}
}

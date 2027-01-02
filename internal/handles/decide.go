package handles

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (r *Resolver) decide(ctx context.Context, req Request, age time.Duration, fresh bool) Result {
	claim := r.cfg.BeginIdentityReadinessClaim()
	if claim == nil || !claim() {
		return unavailable(ReasonNotReady)
	}
	tip, err := r.cfg.Headers.TipRef()
	if err != nil {
		return unavailable(readErrorReason(ctx))
	}
	snap, err := r.cfg.Snapshots.GetSnapshot()
	if err != nil {
		return unavailable(readErrorReason(ctx))
	}
	defer snap.Release()
	view := decisionView{}
	view.candidates, err = snap.Candidates(ctx, req)
	switch {
	case errors.Is(err, sidecar.ErrLookupUnavailable):
		return unavailable(ReasonNotReady)
	case err != nil:
		return unavailable(readErrorReason(ctx))
	case view.candidates.Incomplete:
		return unavailable(ReasonStoreError)
	case view.candidates.Truncated:
		return unavailable(ReasonNotReady)
	case view.candidates.Overflow || len(view.candidates.Rows) > MaxCandidateRows:
		return unavailable(ReasonCandidateOverflow)
	}

	rows := make([]*candidate, 0, len(view.candidates.Rows))
	for _, row := range view.candidates.Rows {
		c, reason := r.readCandidate(ctx, snap, req, row)
		if reason != "" {
			return unavailable(reason)
		}
		if c != nil {
			rows = append(rows, c)
		}
	}
	distinct := r.checkRevocations(ctx, snap, rows, tip, age, fresh)
	if ctx.Err() != nil {
		return unavailable(ReasonTimeout)
	}
	stamp := &decisionStamp{claim: claim, tip: tip}
	noStore := false
	for _, row := range rows {
		if row.reason != "" {
			return unavailable(row.reason)
		}
		if row.fact.entryRead {
			if stamp.entrySeqs == nil {
				stamp.entrySeqs = make(map[string]entryStamp)
			}
			// A committed insert or move already passed CAS against snap1.
			stamp.entrySeqs[row.revoke.String()] = entryStamp{seq: row.fact.entrySeq}
		}
		noStore = noStore || row.fact.noStore
		if row.fact.kind != revocationDrop {
			stamp.facts = append(stamp.facts, row.fact)
		}
	}
	// Apply each eviction once, even when several rows share the same write.
	// A conflicting victim must force a retry even if both snapshots miss it.
	for _, row := range distinct {
		if key := row.fact.evictedKey; key != "" {
			expected, read := stamp.entrySeqs[key]
			if read && expected.seq != row.fact.evictedSeq {
				expected.changed = true
			} else {
				expected.seq = 0
			}
			stamp.entrySeqs[key] = expected
		}
	}
	winner, reason := selectBinding(rows)
	result := unavailable(reason)
	result.Evidence.NoStore = noStore
	if len(stamp.facts) != 0 {
		result.stamp = stamp
	}
	if winner == nil {
		return result
	}

	subject := winner.binding.IdentityKey
	view.advert, err = snap.SelectAdvert(ctx, subject)
	switch {
	case ctx.Err() != nil:
		return unavailable(ReasonTimeout)
	case err != nil:
		result.Reason = ReasonStoreError
	case view.advert.NotReady || view.advert.Truncated:
		result.Reason = ReasonNotReady
	case view.advert.Host == "":
		result.Reason = ReasonNoMessageBox
	default:
		if reason := view.readSequences(ctx, snap); reason != "" {
			return unavailable(reason)
		}
		if ctx.Err() != nil {
			return unavailable(ReasonTimeout)
		}
		winner.binding.MessageBox = view.advert.Host
		stamp.view, stamp.advertSubject, stamp.winner = view, subject, winner.fact
		return Result{
			Outcome: OutcomeFound, Binding: &winner.binding, stamp: stamp,
			Evidence: Evidence{DecidedAt: r.gate.now(), NoStore: noStore, Revocation: &RevocationEvidence{
				CheckedAt: winner.fact.checkedAt, Agreeing: winner.fact.agreeing, Fresh: winner.fact.fresh,
			}},
		}
	}
	return result
}

func (r *Resolver) checkRevocations(ctx context.Context, snap DecisionSnapshot, rows []*candidate, tip headers.TipRef, age time.Duration, fresh bool) []*candidate {
	byOutpoint := make(map[transaction.Outpoint]*candidate, len(rows))
	distinct := make([]*candidate, 0, len(rows))
	for _, row := range rows {
		if byOutpoint[row.revoke] == nil {
			byOutpoint[row.revoke] = row
			distinct = append(distinct, row)
		}
	}
	var checks sync.WaitGroup
	workers := min(4, len(distinct))
	for worker := range workers {
		checks.Go(func() {
			for i := worker; i < len(distinct) && ctx.Err() == nil; i += workers {
				c := distinct[i]
				c.fact, c.reason = r.revocations.evidence(ctx, snap, c.revoke, tip, age, fresh)
			}
		})
	}
	checks.Wait()
	for _, row := range rows {
		shared := byOutpoint[row.revoke]
		row.fact, row.reason = shared.fact, shared.reason
	}
	return distinct
}

func selectBinding(rows []*candidate) (*candidate, Reason) {
	valid := make(map[string]bool)
	var winner *candidate
	for _, row := range rows {
		if row.fact.kind == revocationUnspent && row.binding.Certificate != nil {
			valid[row.binding.IdentityKey] = true
			if winner == nil {
				winner = row // The candidate view is newest first.
			}
		}
	}
	if len(valid) > 1 {
		return nil, ReasonAmbiguousBinding
	}
	reason := ReasonPeersUnconfirmed
	for _, row := range rows {
		if valid[row.binding.IdentityKey] {
			continue
		}
		switch row.fact.kind {
		case revocationDisputed:
			reason = ReasonRevocationDisputed
		case revocationUnknown:
			if reason != ReasonRevocationDisputed {
				reason = ReasonRevocationUnknown
			}
		case revocationUnspent:
			if reason == ReasonPeersUnconfirmed {
				reason = ReasonCertificateProfile
			}
		default:
			continue
		}
		if winner != nil {
			return nil, ReasonAmbiguousBinding
		}
	}
	if winner != nil {
		return winner, ""
	}
	return nil, reason
}

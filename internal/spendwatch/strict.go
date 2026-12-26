package spendwatch

import (
	"context"
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// strictWithoutDeadlineTimeout bounds a strict check whose ctx has no
// deadline: the two default minimum 429 cool-downs one call may wait out,
// plus the shared no-deadline limit for the requests themselves.
const strictWithoutDeadlineTimeout = 2*time.Minute + checkWithoutDeadlineTimeout

// StrictRefusal is why a strict check refused. Reason is ReasonRateLimited,
// ReasonTimeout or ReasonNotEnoughProviders for a refusal that says nothing
// about the coin (EveryCoin), else StatusSpent or StatusUnknown. Provider
// names the provider whose answer refused, when one did. Reason stays the
// first refusal; outage is set when it is about this coin but a later answer
// in the same check would refuse every coin now: a provider failing to answer
// (txsource.Unavailable), a daily cap, or a 429 hold not waited for because
// of the re-ask cap or the deadline, or because it was beyond the bound.
type StrictRefusal struct {
	Reason   string
	Provider string
	outage   bool
}

// EveryCoin reports whether the refusal would refuse any coin asked now.
func (r StrictRefusal) EveryCoin() bool {
	return r.outage || r.Reason == ReasonRateLimited || r.Reason == ReasonTimeout || r.Reason == ReasonNotEnoughProviders
}

// CheckUnspentEverywhere checks each configured provider without consulting
// the answer cache. An unavailable or unverifiable answer refuses the coin.
// A verified report naming the same transaction is also eligible when
// retrying an already-durable transaction.
func (w *Watcher) CheckUnspentEverywhere(ctx context.Context, outpoint, retryTxID string) bool {
	ok, _ := w.CheckUnspentEverywhereDetailed(ctx, outpoint, retryTxID)
	return ok
}

// CheckUnspentEverywhereDetailed is CheckUnspentEverywhere with the reason
// for a refusal. A provider's 429 hold is waited out within
// txsource.WaitCooldownWithinBound's bound, never past ctx's deadline, and
// the provider must then answer afresh; it is re-asked at most twice. The retry question (retryTxID set)
// also accepts a verified spend by retryTxID and sets aside the "cannot
// confirm" reply of a provider that cannot name a spend, but needs an answer
// from at least one provider that can.
func (w *Watcher) CheckUnspentEverywhereDetailed(ctx context.Context, outpoint, retryTxID string) (bool, StrictRefusal) {
	key, txid, vout, ok := normalize(outpoint)
	if !ok {
		return false, StrictRefusal{Reason: StatusUnknown}
	}
	if len(w.names) == 0 {
		return false, StrictRefusal{Reason: ReasonNotEnoughProviders}
	}
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, strictWithoutDeadlineTimeout)
		defer cancel()
	}
	if err := w.lim.wait(ctx); err != nil {
		return false, StrictRefusal{Reason: ReasonTimeout}
	}
	s := strictCheck{w: w, key: key, txid: txid, vout: vout, retryTxID: retryTxID, reasks: map[int]int{}}
	var paced []txsource.PacedProvider
	for i := range w.names {
		r, err := s.ask(ctx, i)
		if err != nil {
			return false, StrictRefusal{Reason: ReasonTimeout}
		}
		if r.refusal != nil && !r.refusal.DailyCap && !r.refusal.Cooldown {
			paced = append(paced, txsource.PacedProvider{Index: i, Until: r.refusal.Until})
		} else {
			s.judge(i, r)
		}
	}
	_, err := txsource.WaitForPacedProviders(ctx, paced, func(i int) (bool, *txsource.GateRefusal, error) {
		r, err := s.ask(ctx, i)
		if r.refusal != nil && !r.refusal.DailyCap && !r.refusal.Cooldown {
			return false, r.refusal, err
		}
		s.judge(i, r)
		return false, nil, err
	})
	if err != nil || ctx.Err() != nil {
		s.refuse(ReasonTimeout, "")
	}
	if s.refused.Reason == "" && retryTxID != "" && !s.namer {
		s.refuse(ReasonNotEnoughProviders, "")
	}
	if s.outage && s.refused.Reason != "" && !s.refused.EveryCoin() {
		s.refused.outage = true
	}
	return s.refused.Reason == "", s.refused
}

// strictCheck is one strict check's state; namer is set once a provider
// that can name a spend has answered, outage once an answer would refuse
// every coin now (StrictRefusal's outage).
type strictCheck struct {
	w         *Watcher
	key, txid string
	vout      uint32
	retryTxID string
	waited    time.Duration
	reasks    map[int]int // re-asks after a 429 hold, per provider
	namer     bool
	outage    bool
	refused   StrictRefusal
}

// strictReasksAfterHold caps the re-asks of one provider after a 429 hold
// in one strict call, waited or not: at most three requests to it.
const strictReasksAfterHold = 2

// ask asks provider i, waiting out its 429 hold within the bound and asking
// again. A hold not waited for comes back as the reply's Cooldown refusal.
// The error is ctx's, once ctx has ended.
func (s *strictCheck) ask(ctx context.Context, i int) (reply, error) {
	for {
		r, err := s.w.ask(ctx, i, s.key, s.txid, s.vout)
		if err != nil {
			return r, err
		}
		hold, minimum := s.hold(i, r)
		if hold == nil {
			return r, nil
		}
		r.refusal = hold
		if deadline, ok := ctx.Deadline(); s.reasks[i] >= strictReasksAfterHold || ok && !hold.Until.Before(deadline) {
			s.outage = true
			return r, nil
		}
		if s.refused.Reason != "" {
			// Not judged against the bound: the check has already refused.
			return r, nil
		}
		waited, err := txsource.WaitCooldownWithinBound(ctx, hold.Until, minimum, &s.waited)
		if err != nil {
			return r, err
		}
		if !waited {
			s.outage = true
			return r, nil
		}
		s.reasks[i]++
	}
}

// hold is provider i's 429 hold behind reply r: a cool-down refusal, or a
// 429 to this request (txsource's plain miss while its gate holds).
func (s *strictCheck) hold(i int, r reply) (*txsource.GateRefusal, time.Duration) {
	if s.w.providers == nil || r.usable || r.claimedSpend {
		return nil, 0
	}
	if r.refusal != nil && !r.refusal.Cooldown || r.refusal == nil && !errors.Is(r.err, txsource.ErrMiss) {
		return nil, 0
	}
	hold, minimum := s.w.providers.CooldownHold(s.w.names[i])
	if hold == nil {
		hold = r.refusal
	}
	return hold, minimum
}

// judge applies provider i's settled reply.
func (s *strictCheck) judge(i int, r reply) {
	name := s.w.names[i]
	switch {
	case r.usable && !r.ans.spent:
		s.namer = s.namer || txsource.CanNameSpend(name)
	case r.usable && s.retryTxID != "" && r.ans.txid == s.retryTxID:
		s.namer = true
	case s.retryTxID != "" && !txsource.CanNameSpend(name) && txsource.CannotConfirm(r.err):
		// Set aside: this provider cannot tell a spend by retryTxID apart.
	case r.refusal != nil || errors.Is(r.err, errRateLimited):
		s.outage = s.outage || r.refusal != nil && r.refusal.DailyCap
		s.refuse(ReasonRateLimited, name)
	case r.claimedSpend:
		s.refuse(StatusSpent, name)
	case txsource.Unavailable(r.err):
		s.outage = true
		s.refuse(ReasonNotEnoughProviders, name)
	default:
		s.refuse(StatusUnknown, name)
	}
}

// refuse keeps the first refusal. A later one may be a hold that ask did not
// wait for only because the check had already refused; it says nothing about
// other coins, whose own checks meet that hold and decide then.
func (s *strictCheck) refuse(reason, provider string) {
	if s.refused.Reason == "" {
		s.refused = StrictRefusal{Reason: reason, Provider: provider}
	}
}

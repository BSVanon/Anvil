package spendwatch

import (
	"context"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// errNoUsableAnswer means no provider asked in a lookup gave a usable
// answer: each had an error, was refused by its gate and could not be
// waited for, or named a spend that did not verify. resolve wraps the last
// such reason in it. Check and the poll loop treat it like any other lookup
// error: never spent=true.
var errNoUsableAnswer = errors.New("spendwatch: no provider has a usable spent-status answer")

var errProvidersDisagree = errors.New("spendwatch: providers disagree")

// errNoVerifier is what a claimed spend gets with no Config.Verifier to
// check it: the fail-closed default.
var errNoVerifier = errors.New("spendwatch: no spend verifier is configured")

// builtinProvider names the one provider resolve asks when no Providers is
// configured: this package's own WhatsOnChain client (woc.go).
const builtinProvider = txsource.WhatsOnChain

// reply is one provider's part in a lookup.
type reply struct {
	ans          answer
	usable       bool                  // ans is an unspent report or a verified spend
	claimedSpend bool                  // the raw reply named a spend, verified or not
	refusal      *txsource.GateRefusal // set when the provider's gate refused the call
	err          error                 // why it is not usable
}

// resolve answers outpoint's spent status and exhausts the providers available
// within ctx, so a later verified spend always wins. Check and polling require
// one unspent answer; CheckDetailed requires two. It first waits on the
// Watcher's limiter, bounded by ctx, then asks the providers (w.names, fixed at
// New) in order without waiting, skipping one whose gate refuses right now. If
// none gave a usable answer and one or more were skipped only for pacing (never
// for a daily cap), it waits, bounded by ctx, for whichever frees first.
//
// A claimed spend counts only once the Verifier accepts it. One that does
// not verify counts exactly like no answer from that provider, so the next
// one is asked: a hostile provider can delay an answer, never make one. Once
// ctx has ended, resolve returns ctx's error, never an answer; with no
// usable answer from any provider it returns errNoUsableAnswer.
func (w *Watcher) resolve(ctx context.Context, outpoint, txid string, vout uint32, unspentAnswers int) (answer, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, resolveWithoutDeadlineTimeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return answer{}, err // before taking a limiter slot
	}
	if err := w.lim.wait(ctx); err != nil {
		return answer{}, err
	}
	var waitFor []txsource.PacedProvider
	var last error
	seen := make(map[int]reply, len(w.names))
	for i := range w.names {
		r, err := w.ask(ctx, i, outpoint, txid, vout)
		if err != nil {
			return answer{}, err
		}
		seen[i] = r
		if r.usable {
			return w.settle(ctx, i, r.ans, outpoint, txid, vout, seen, unspentAnswers)
		}
		last = r.err
		if r.refusal != nil && !r.refusal.DailyCap {
			waitFor = append(waitFor, txsource.PacedProvider{Index: i, Until: r.refusal.Until})
		}
	}
	var settled answer
	done, err := txsource.WaitForPacedProviders(ctx, waitFor, func(i int) (bool, *txsource.GateRefusal, error) {
		r, err := w.ask(ctx, i, outpoint, txid, vout)
		if err != nil {
			return false, nil, err
		}
		seen[i] = r
		if r.usable {
			settled, err = w.settle(ctx, i, r.ans, outpoint, txid, vout, seen, unspentAnswers)
			return err == nil, nil, err
		}
		last = r.err
		if r.refusal != nil && !r.refusal.DailyCap {
			return false, r.refusal, nil
		}
		return false, nil, nil
	})
	if err != nil {
		return answer{}, err
	}
	if done {
		return settled, nil
	}
	if last == nil {
		return answer{}, errNoUsableAnswer
	}
	return answer{}, fmt.Errorf("%w: %w", errNoUsableAnswer, last)
}

// settle returns names[i]'s usable answer: a verified spend as it is, an
// "unspent" after its second opinion.
func (w *Watcher) settle(ctx context.Context, i int, ans answer, outpoint, txid string, vout uint32, seen map[int]reply, unspentAnswers int) (answer, error) {
	if ans.spent {
		return ans, nil
	}
	return w.withSecondOpinion(ctx, i, ans, outpoint, txid, vout, seen, unspentAnswers)
}

// withSecondOpinion walks every other configured provider in order, wrapping
// at the end, and accepts an unspent-only provider as another answer. Reaching
// the caller's unspent threshold does not stop the walk: every provider
// available within ctx is asked, and any verified spend wins. A raw spend
// claim that does not verify is ignored as proof and logged by ask.
func (w *Watcher) withSecondOpinion(ctx context.Context, i int, first answer, outpoint, txid string, vout uint32, seen map[int]reply, unspentAnswers int) (answer, error) {
	first.agreeing = 1
	disagreed := false
	countedRefusal := make(map[int]bool)
	countedAnswer := map[int]bool{i: true}
	var waitFor []txsource.PacedProvider
	var settled answer

	consider := func(j int, r reply) bool {
		if r.claimedSpend && !r.usable {
			disagreed = true
		}
		if r.refusal != nil {
			if !countedRefusal[j] {
				w.counters.secondOpinionSkipped.Add(1)
				countedRefusal[j] = true
			}
		}
		if !r.usable {
			return false
		}
		if countedAnswer[j] {
			return false
		}
		countedAnswer[j] = true
		if r.ans.spent {
			settled = r.ans
			return true
		}
		first.agreeing++
		return false
	}
	queuePaced := func(j int, r reply) {
		if r.refusal == nil || r.refusal.DailyCap || r.refusal.Cooldown {
			return
		}
		if deadline, ok := ctx.Deadline(); ok && !r.refusal.Until.Before(deadline) {
			return
		}
		waitFor = append(waitFor, txsource.PacedProvider{Index: j, Until: r.refusal.Until})
	}

	for offset := 1; offset < len(w.names); offset++ {
		j := (i + offset) % len(w.names)
		if prior, ok := seen[j]; ok {
			if consider(j, prior) {
				return settled, nil
			}
			queuePaced(j, prior)
			continue
		}
		r, err := w.ask(ctx, j, outpoint, txid, vout)
		if err != nil {
			return answer{}, err
		}
		if consider(j, r) {
			return settled, nil
		}
		queuePaced(j, r)
	}

	done, err := txsource.WaitForPacedProviders(ctx, waitFor, func(j int) (bool, *txsource.GateRefusal, error) {
		r, err := w.ask(ctx, j, outpoint, txid, vout)
		if err != nil {
			return false, nil, err
		}
		if consider(j, r) {
			return true, nil, nil
		}
		if r.refusal == nil || r.refusal.DailyCap || r.refusal.Cooldown {
			return false, nil, nil
		}
		if deadline, ok := ctx.Deadline(); ok && !r.refusal.Until.Before(deadline) {
			return false, nil, nil
		}
		return false, r.refusal, nil
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return answer{}, ctxErr
	}
	if done {
		return settled, nil
	}
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return answer{}, err
	}
	if first.agreeing >= unspentAnswers {
		return first, nil
	}
	if disagreed {
		return answer{}, fmt.Errorf("%w: %w", errNoUsableAnswer, errProvidersDisagree)
	}
	return answer{}, errNoUsableAnswer
}

// ask asks provider names[i] once about txid:vout without waiting on its gate,
// and verifies a claimed spend. The error is ctx's, once ctx has ended, and
// nothing else: whatever else makes the reply not usable is in the reply.
func (w *Watcher) ask(ctx context.Context, i int, outpoint, txid string, vout uint32) (reply, error) {
	if err := ctx.Err(); err != nil {
		return reply{}, err
	}
	name := w.names[i]
	spent, spender, confirmed, err := w.spentStatus(ctx, name, txid, vout)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reply{}, ctxErr
		}
		r := reply{err: fmt.Errorf("%s: %w", name, err)}
		errors.As(err, &r.refusal)
		return r, nil
	}
	if !spent {
		return reply{usable: true}, nil
	}
	vin, err := w.verify(ctx, outpoint, spender)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reply{}, ctxErr
		}
		var panicFailure verificationPanic
		if errors.As(err, &panicFailure) {
			w.noteUnverifiable(ctx, name, err)
			return reply{claimedSpend: true, err: fmt.Errorf("%s's claimed spend did not verify: %w", name, err)}, nil
		}
		w.noteUnverifiable(ctx, name, err)
		return reply{claimedSpend: true, err: fmt.Errorf("%s's claimed spend %s did not verify: %w", name, spender, err)}, nil
	}
	return reply{ans: answer{spent: true, txid: spender, vin: vin, confirmed: confirmed, provider: name}, usable: true, claimedSpend: true}, nil
}

// spentStatus asks provider name for txid:vout's raw, unverified spent
// status: the built-in client when no Providers is configured, else that
// provider's client in Providers, through the gate every other caller in
// the process shares for it.
func (w *Watcher) spentStatus(ctx context.Context, name, txid string, vout uint32) (bool, string, bool, error) {
	if w.providers == nil {
		ans, err := w.woc.spent(ctx, txid, vout)
		return ans.spent, ans.txid, ans.confirmed, err
	}
	return w.providers.SpentStatus(ctx, name, txid, vout)
}

// verify checks a claimed spend with the Verifier, failing closed without
// one. It returns as soon as ctx ends, with ctx's error, even when the
// Verifier's transaction source does not itself honour ctx; the Verifier
// then finishes in the background. A Verifier that panics fails the check.
func (w *Watcher) verify(ctx context.Context, outpoint, spender string) (int, error) {
	if w.verifier == nil {
		return -1, errNoVerifier
	}
	type result struct {
		vin int
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- result{vin: -1, err: verificationPanic(fmt.Sprintf("spend verifier panicked: %T", p))}
			}
		}()
		vin, err := w.verifier(ctx, outpoint, spender)
		done <- result{vin: vin, err: err}
	}()
	select {
	case got := <-done:
		return got.vin, got.err
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

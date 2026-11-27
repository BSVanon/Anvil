package spendwatch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// errNoUsableAnswer means no provider asked in a lookup gave a usable
// answer: each had an error, was refused by its gate and could not be
// waited for, or named a spend that did not verify. resolve wraps the last
// such reason in it. Check and the poll loop treat it like any other lookup
// error: never spent=true.
var errNoUsableAnswer = errors.New("spendwatch: no provider has a usable spent-status answer")

// errNoVerifier is what a claimed spend gets with no Config.Verifier to
// check it: the fail-closed default.
var errNoVerifier = errors.New("spendwatch: no spend verifier is configured")

// builtinProvider names the one provider resolve asks when no Providers is
// configured: this package's own WhatsOnChain client (woc.go).
const builtinProvider = txsource.WhatsOnChain

// secondOpinionTimeout is the most time a second opinion may take. A lookup
// whose ctx has less than this left skips it. A var so tests can shorten it.
var secondOpinionTimeout = 3 * time.Second

// reply is one provider's part in a lookup.
type reply struct {
	ans     answer
	usable  bool                  // ans is a final answer: unspent, or a verified spend
	refusal *txsource.GateRefusal // set when the provider's gate refused the call
	err     error                 // why it is not usable
}

// resolve answers outpoint's spent status: the one decision Check and the
// poll loop both act on. It first waits on the Watcher's limiter, bounded
// by ctx, then asks the providers (w.names, fixed at New) in order without
// waiting, skipping one whose gate refuses right now. If none gave a
// usable answer and one or more were skipped only for pacing (never for a
// daily cap), it waits, bounded by ctx, for whichever of those frees first
// and asks it, then the next.
//
// A claimed spend counts only once the Verifier accepts it. One that does
// not verify counts exactly like no answer from that provider, so the next
// one is asked: a hostile provider can delay an answer, never make one. A
// usable "unspent" gets one second opinion (withSecondOpinion). Once ctx
// has ended, resolve returns ctx's error, never an answer; with no usable
// answer from any provider it returns errNoUsableAnswer.
func (w *Watcher) resolve(ctx context.Context, outpoint, txid string, vout uint32) (answer, error) {
	if err := ctx.Err(); err != nil {
		return answer{}, err // before taking a limiter slot
	}
	if err := w.lim.wait(ctx); err != nil {
		return answer{}, err
	}
	var waitFor []txsource.PacedProvider
	var last error
	for i := range w.names {
		r, err := w.ask(ctx, i, outpoint, txid, vout, false)
		if err != nil {
			return answer{}, err
		}
		if r.usable {
			return w.settle(ctx, i, r.ans, outpoint, txid, vout)
		}
		last = r.err
		if r.refusal != nil && !r.refusal.DailyCap {
			waitFor = append(waitFor, txsource.PacedProvider{Index: i, Until: r.refusal.Until})
		}
	}
	var settled answer
	done, err := txsource.WaitForPacedProviders(ctx, waitFor, func(i int) (bool, *txsource.GateRefusal, error) {
		r, err := w.ask(ctx, i, outpoint, txid, vout, false)
		if err != nil {
			return false, nil, err
		}
		if r.usable {
			settled, err = w.settle(ctx, i, r.ans, outpoint, txid, vout)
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
func (w *Watcher) settle(ctx context.Context, i int, ans answer, outpoint, txid string, vout uint32) (answer, error) {
	if ans.spent {
		return ans, nil
	}
	return w.withSecondOpinion(ctx, i, ans, outpoint, txid, vout)
}

// withSecondOpinion takes first, a usable "unspent" from names[i], and asks
// for one second opinion: from the next provider after it in order that
// can name a spend (txsource.CanNameSpend), never wrapping around, and
// without waiting on that provider's gate. The second opinion has
// secondOpinionTimeout at most, never past ctx, and is skipped when ctx has
// less than that left. Only a verified spend overrides first; anything
// else, the second opinion's own deadline included, leaves first standing,
// and a gate refusal is counted (SecondOpinionsSkipped). Once ctx itself
// has ended, the result is ctx's error.
func (w *Watcher) withSecondOpinion(ctx context.Context, i int, first answer, outpoint, txid string, vout uint32) (answer, error) {
	j := i + 1
	for j < len(w.names) && !txsource.CanNameSpend(w.names[j]) {
		j++
	}
	if j >= len(w.names) {
		return first, nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < secondOpinionTimeout {
		return first, nil
	}
	sub, cancel := context.WithTimeout(ctx, secondOpinionTimeout)
	defer cancel()
	second, err := w.ask(sub, j, outpoint, txid, vout, false)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return answer{}, ctxErr
	}
	switch {
	case err != nil: // the second opinion's own deadline: first stands
	case second.refusal != nil:
		w.counters.secondOpinionSkipped.Add(1)
	case second.usable && second.ans.spent:
		return second.ans, nil
	}
	return first, nil
}

// ask asks provider names[i] once about txid:vout, waiting out its gate's
// pacing only with wait, and verifies a claimed spend. The error is ctx's,
// once ctx has ended, and nothing else: whatever else makes the reply not
// usable is in the reply.
func (w *Watcher) ask(ctx context.Context, i int, outpoint, txid string, vout uint32, wait bool) (reply, error) {
	if err := ctx.Err(); err != nil {
		return reply{}, err
	}
	name := w.names[i]
	spent, spender, confirmed, err := w.spentStatus(ctx, name, txid, vout, wait)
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
	if err := w.verify(ctx, outpoint, spender); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reply{}, ctxErr
		}
		w.noteUnverifiable(name, outpoint, spender, err)
		return reply{err: fmt.Errorf("%s's claimed spend %s did not verify: %w", name, spender, err)}, nil
	}
	return reply{ans: answer{spent: true, txid: spender, confirmed: confirmed}, usable: true}, nil
}

// spentStatus asks provider name for txid:vout's raw, unverified spent
// status: the built-in client when no Providers is configured, else that
// provider's client in Providers, through the gate every other caller in
// the process shares for it.
func (w *Watcher) spentStatus(ctx context.Context, name, txid string, vout uint32, wait bool) (bool, string, bool, error) {
	if w.providers == nil {
		ans, err := w.woc.spent(ctx, txid, vout)
		return ans.spent, ans.txid, ans.confirmed, err
	}
	if wait {
		return w.providers.WaitSpentStatus(ctx, name, txid, vout)
	}
	return w.providers.SpentStatus(ctx, name, txid, vout)
}

// verify checks a claimed spend with the Verifier, failing closed without
// one. It returns as soon as ctx ends, with ctx's error, even when the
// Verifier's transaction source does not itself honour ctx; the Verifier
// then finishes in the background. A Verifier that panics fails the check.
func (w *Watcher) verify(ctx context.Context, outpoint, spender string) error {
	if w.verifier == nil {
		return errNoVerifier
	}
	done := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- fmt.Errorf("spend verifier panicked: %v", p)
			}
		}()
		done <- w.verifier(ctx, outpoint, spender)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

package spendwatch

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// errNoUsableAnswer means every provider tried for this resolve either had
// nothing usable (an error, including being paced, gated or
// 429-cooling-down) or named a spend that did not verify. Check and the
// poll loop treat it exactly like any other per-provider error: never
// spent=true.
var errNoUsableAnswer = errors.New("spendwatch: no provider has a usable spent-status answer")

// builtinProvider names the single always-available fallback resolve tries
// when no Providers is configured: this package's own WhatsOnChain client
// (woc.go), paced by its own blocking limiter exactly as before Providers
// existed. Check and the poll loop both already wait() for it, so this
// path keeps doing that rather than switching to the non-blocking gate
// model a configured Providers' clients use (see internal/txsource/gate.go
// for why the two are different).
const builtinProvider = txsource.WhatsOnChain

// SetVerifier supplies the check a provider's "spent" answer must pass
// before Check or the poll loop will ever report it (see ScriptVerifier,
// in verifier.go). Replacing it with nil returns to the fail-closed
// default: no verifier configured means a "spent" answer is never usable,
// from any provider.
func (w *Watcher) SetVerifier(fn func(ctx context.Context, outpoint, spendingTxid string) error) {
	w.mu.Lock()
	w.verifier = fn
	w.mu.Unlock()
}

// SetProviders supplies the outside providers Check and the poll loop try,
// in order, for a watched outpoint's spent status — the same client and
// gate every other caller in the process shares for that provider (see
// internal/txsource). Replacing it with nil (or an empty order) returns to
// trying only the built-in WhatsOnChain client this package configures
// itself (WoCBase, HTTPClient, RequestGap, BackoffBase, BackoffMax).
func (w *Watcher) SetProviders(p *txsource.Providers, order []string) {
	w.mu.Lock()
	w.providers = p
	w.providerOrder = order
	w.mu.Unlock()
}

// SecondOpinionsSkipped counts how many times an unspent answer's second
// opinion (see resolve) was skipped because the next provider's gate did
// not allow it right now — never counted because that provider simply did
// not know. It is a separate counter from Stats so that method's existing
// two-value signature, which internal/ordtrack already destructures
// positionally, does not have to change.
func (w *Watcher) SecondOpinionsSkipped() int64 {
	return w.secondOpinionSkipped.Load()
}

// activeProviders returns the configured provider list and names to try,
// under lock: the externally supplied Providers/order when both are set,
// else the single built-in client. providerNames and askProvider both
// derive from this one place so they can never disagree about which mode
// is active.
func (w *Watcher) activeProviders() (*txsource.Providers, []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.providers != nil && len(w.providerOrder) > 0 {
		return w.providers, w.providerOrder
	}
	return nil, []string{builtinProvider}
}

// providerNames returns the provider names resolve tries, in order.
func (w *Watcher) providerNames() []string {
	_, names := w.activeProviders()
	return names
}

// askProvider asks name for txid:vout's raw (unverified) spent status: the
// built-in client when no Providers is configured, else that name's
// client in the configured Providers — the same call FetchRawTx/
// FetchProof already share that provider's gate through.
func (w *Watcher) askProvider(ctx context.Context, name, txid string, vout uint32) (spent bool, spendingTxid string, confirmed bool, err error) {
	providers, _ := w.activeProviders()
	if providers == nil {
		ans, err := w.woc.spent(ctx, txid, vout)
		return ans.spent, ans.txid, ans.confirmed, err
	}
	return providers.SpentStatus(name, txid, vout)
}

// tryProvider asks name for outpoint's spent status and, when it claims a
// spend, verifies it before it is trusted. ok=false covers everything not
// safe to use as a final answer right now: the provider had nothing
// (pacedSkip reports specifically a gate/pacing refusal, via the bare,
// unwrapped txsource.ErrMiss — see Providers.SpentStatus's doc), or it
// claimed a spend that does not verify — including when no Verifier is
// configured at all, the fail-closed default.
func (w *Watcher) tryProvider(ctx context.Context, name, outpoint, txid string, vout uint32) (ans answer, ok bool, pacedSkip bool) {
	spent, spender, confirmed, err := w.askProvider(ctx, name, txid, vout)
	if err != nil {
		return answer{}, false, errors.Is(err, txsource.ErrMiss)
	}
	if !spent {
		return answer{}, true, false
	}
	w.mu.Lock()
	verify := w.verifier
	w.mu.Unlock()
	if verify == nil || verify(ctx, outpoint, spender) != nil {
		return answer{}, false, false
	}
	return answer{spent: true, txid: spender, confirmed: confirmed}, true, false
}

// resolve answers outpoint's spent status by trying each configured
// provider in order (providerNames) — the one shared decision Check and
// the poll loop both act on.
//
// A provider's "spent" that verifies wins immediately. A provider's usable
// "unspent" gets exactly one second opinion, from the next provider in
// order, but only when that provider's gate allows it right now — never
// blocking for one. The second opinion overrides the first only by also
// naming a verified spend; agreeing, or having nothing usable itself,
// leaves the first unspent answer standing, and a gate refusal
// specifically is counted (SecondOpinionsSkipped) rather than confused
// with a provider that simply does not know.
//
// Every "spent" this returns has already passed script verification
// (tryProvider); an unverifiable spend, from a hostile or buggy provider,
// is indistinguishable here from that provider being unreachable — it
// costs a delay while the next provider is tried, never a false positive.
// With nothing usable from any provider, this returns errNoUsableAnswer:
// Check and the poll loop never report spent=true on anything else.
func (w *Watcher) resolve(ctx context.Context, outpoint, txid string, vout uint32) (answer, error) {
	names := w.providerNames()
	for i, name := range names {
		ans, ok, _ := w.tryProvider(ctx, name, outpoint, txid, vout)
		if !ok {
			continue
		}
		if ans.spent {
			return ans, nil
		}
		if j := i + 1; j < len(names) {
			second, ok2, paced := w.tryProvider(ctx, names[j], outpoint, txid, vout)
			if paced {
				w.secondOpinionSkipped.Add(1)
			} else if ok2 && second.spent {
				return second, nil
			}
		}
		return ans, nil
	}
	return answer{}, errNoUsableAnswer
}

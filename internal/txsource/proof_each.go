package txsource

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// FetchProofEach asks each configured provider's proof endpoint for txid's
// merkle proof, in the configured order, and hands every well-formed proof
// to try. A nil error from try accepts that proof: FetchProofEach returns
// nil at once and the later providers are never asked, so a proof that
// checks out early spends no other provider's budget. An error from try
// rejects that proof, and the next provider is asked, exactly as for a
// provider that could not answer.
//
// FetchProof (providers.go) still returns the first well-formed proof
// unchecked; FetchProofEach is for a caller that checks each proof itself
// before using it (internal/spv's ProofFetcher checks it against this
// node's own headers), so one provider's wrong or malformed proof no longer
// ends the search.
//
// Once every provider has failed or been rejected, the error wraps ErrMiss
// and names each provider with the reason it was passed over: try's own
// error text for a rejected proof, and a fixed description for a provider
// that did not answer with one. A provider's network error is logged at
// debug level but kept out of the returned error, which a caller may hand
// to a client (GET /tx/{txid}/beef does).
func (p *Providers) FetchProofEach(ctx context.Context, txid string, try func(Proof) error) error {
	if p == nil {
		return ErrMiss
	}
	if try == nil {
		return errors.New("txsource: FetchProofEach needs a try function")
	}
	if !ValidTxid(txid) {
		return fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	return p.fetchProofEach(ctx, txid, try)
}

// fetchProofEach supplies the common two-pass search used by FetchProof and
// FetchProofEach. The first pass never waits. If every usable answer failed
// and a provider was skipped only for its steady-state request gap, the
// shared waiter wakes at the earliest slot and re-probes all queued providers.
func (p *Providers) fetchProofEach(ctx context.Context, txid string, accept func(Proof) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reasons := make([][]string, len(p.clients))
	tryProvider := func(i int) (bool, *GateRefusal, error) {
		c := p.clients[i]
		proofs, err := c.fetchProof(ctx, txid)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, nil, ctxErr
			}
			var refusal *GateRefusal
			if errors.As(err, &refusal) && !refusal.DailyCap && !refusal.Cooldown {
				return false, refusal, nil
			}
			p.logger.Debug("txsource: provider gave no usable proof", "provider", ProviderLabel(c.name), "error_class", netguard.ErrorClass(err))
			reasons[i] = append(reasons[i], proofFetchFailure(err))
			return false, nil, nil
		}
		for _, proof := range proofs {
			if err := ctx.Err(); err != nil {
				return false, nil, err
			}
			if err := accept(proof); err != nil {
				reasons[i] = append(reasons[i], err.Error())
				continue
			}
			return true, nil, nil
		}
		return false, nil, nil
	}

	queued := make([]PacedProvider, 0, len(p.clients))
	for i := range p.clients {
		done, refusal, err := tryProvider(i)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if refusal != nil {
			queued = append(queued, PacedProvider{Index: i, Until: refusal.Until})
		}
	}
	done, err := WaitForPacedProviders(ctx, queued, tryProvider)
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	flat := make([]string, 0, len(p.clients))
	for i, c := range p.clients {
		if len(reasons[i]) == 0 {
			reasons[i] = append(reasons[i], "no usable reply")
		}
		for _, reason := range reasons[i] {
			flat = append(flat, c.name+": "+reason)
		}
	}
	return fmt.Errorf("%w: no configured provider's proof was accepted (%s)", ErrMiss, strings.Join(flat, "; "))
}

// proofFetchFailure describes why fetchProof gave no proof, in fixed words
// that carry nothing from the provider's reply.
func proofFetchFailure(err error) string {
	switch {
	case errors.Is(err, errProviderNotFound):
		return "has no proof for it"
	case errors.Is(err, ErrMiss):
		return "skipped (paced, over its daily cap, or cooling down after a 429)"
	default:
		return "no usable reply"
	}
}

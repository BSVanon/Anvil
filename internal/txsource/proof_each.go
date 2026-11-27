package txsource

import (
	"errors"
	"fmt"
	"strings"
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
func (p *Providers) FetchProofEach(txid string, try func(Proof) error) error {
	if p == nil {
		return ErrMiss
	}
	if try == nil {
		return errors.New("txsource: FetchProofEach needs a try function")
	}
	if !ValidTxid(txid) {
		return fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	reasons := make([]string, 0, len(p.clients))
	for _, c := range p.clients {
		proof, err := c.fetchProof(txid)
		if err != nil {
			p.logger.Debug("txsource: provider gave no usable proof", "provider", c.name, "txid", txid, "err", err)
			reasons = append(reasons, c.name+": "+proofFetchFailure(err))
			continue
		}
		if err := try(*proof); err != nil {
			reasons = append(reasons, c.name+": "+err.Error())
			continue
		}
		return nil
	}
	return fmt.Errorf("%w: no configured provider's proof was accepted (%s)", ErrMiss, strings.Join(reasons, "; "))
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

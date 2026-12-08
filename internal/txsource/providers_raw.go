package txsource

import (
	"context"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/logquiet"
)

// FetchRawTx retains the shared provider response cap used by every existing
// raw-transaction caller.
func (p *Providers) FetchRawTx(ctx context.Context, txid string) ([]byte, string, error) {
	return p.fetchRawTx(ctx, txid, maxProviderTxHexBytes, -1, false)
}

// FetchRawTxBounded applies a caller's decoded-byte cap to both the encoded
// response read and the decoded transaction allocation.
func (p *Providers) FetchRawTxBounded(ctx context.Context, txid string, maxRawBytes int64) ([]byte, string, error) {
	if maxRawBytes < 0 || maxRawBytes > (maxProviderTxHexBytes-2)/2 {
		return nil, "", errors.New("invalid bounded raw transaction size")
	}
	return p.fetchRawTx(ctx, txid, maxRawBytes*2+2, maxRawBytes, true)
}

// fetchRawTx tries each configured provider in order without waiting. If no
// provider answers and one or more were skipped only for their request gap,
// it waits, bounded by ctx, until the earliest may be ready and re-probes the
// whole queued set. Daily caps and 429 cool-downs remain skips.
func (p *Providers) fetchRawTx(ctx context.Context, txid string, maxHexBytes, maxRawBytes int64, reportOversize bool) ([]byte, string, error) {
	if p == nil {
		return nil, "", ErrMiss
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if !ValidTxid(txid) {
		return nil, "", fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	var raw []byte
	var source string
	oversize := false
	var try func(int) (bool, *GateRefusal, error)
	try = func(i int) (bool, *GateRefusal, error) {
		c := p.clients[i]
		candidate, err := c.fetchRawLimited(ctx, txid, maxHexBytes, maxRawBytes)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, nil, ctxErr
			}
			if errors.Is(err, ErrResponseTooLarge) {
				oversize = true
			}
			var refusal *GateRefusal
			if errors.As(err, &refusal) {
				return false, refusal, nil
			}
			return false, nil, nil
		}
		if err := ctx.Err(); err != nil {
			return false, nil, err
		}
		if verr := verifyBytes(candidate, txid); verr != nil {
			if logquiet.Quiet(ctx) {
				// A log-quiet caller's line names the txid: debug, and no
				// warning slot spent (internal/logquiet).
				p.logger.DebugContext(ctx, "txsource: provider's raw tx bytes did not hash to the requested txid",
					"provider", c.name, "txid", txid, "err", verr)
			} else if p.mismatch.allow(c.name) {
				p.logger.Warn("txsource: provider's raw tx bytes did not hash to the requested txid",
					"provider", c.name, "txid", txid, "err", verr)
			}
			return false, nil, nil
		}
		raw, source = candidate, c.name
		return true, nil, nil
	}

	queued := make([]PacedProvider, 0, len(p.clients))
	for i := range p.clients {
		done, refusal, err := try(i)
		if err != nil {
			return nil, "", err
		}
		if done {
			return raw, source, nil
		}
		if refusal != nil && !refusal.DailyCap && !refusal.Cooldown {
			queued = append(queued, PacedProvider{Index: i, Until: refusal.Until})
		}
	}
	done, err := WaitForPacedProviders(ctx, queued, func(i int) (bool, *GateRefusal, error) {
		done, refusal, err := try(i)
		if refusal != nil && (refusal.DailyCap || refusal.Cooldown) {
			refusal = nil
		}
		return done, refusal, err
	})
	if err != nil {
		return nil, "", err
	}
	if done {
		return raw, source, nil
	}
	if reportOversize && oversize {
		return nil, "", ErrResponseTooLarge
	}
	return nil, "", fmt.Errorf("%w: no configured provider had it", ErrMiss)
}

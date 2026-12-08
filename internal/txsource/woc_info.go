package txsource

import (
	"context"
	"errors"
	"fmt"
)

// FetchWhatsOnChainTxInfo gets WhatsOnChain's /tx/{txid} metadata through
// the configured WhatsOnChain client's shared gate. A steady-state pacing
// gap is waited out within ctx; a 429 cool-down or daily cap remains a skip.
// It is used by SPV's FetchBEEF height lookup and by its ProbeTxSources
// status probe, which tells a 404 (IsNotFound) from every other failure.
// TxStatus deliberately keeps its original ARC/WhatsOnChain sources and
// client.
func (p *Providers) FetchWhatsOnChainTxInfo(ctx context.Context, txid, baseOverride string) ([]byte, error) {
	if p == nil || p.woc == nil {
		return nil, ErrMiss
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ValidTxid(txid) {
		return nil, fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}
	var body []byte
	probe := func(_ int) (bool, *GateRefusal, error) {
		candidate, err := p.woc.fetchTxInfo(ctx, baseOverride, txid)
		if err == nil {
			body = candidate
			return true, nil, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, nil, ctxErr
		}
		var refusal *GateRefusal
		if errors.As(err, &refusal) && !refusal.DailyCap && !refusal.Cooldown {
			return false, refusal, nil
		}
		return false, nil, err
	}
	done, refusal, err := probe(0)
	if err != nil {
		return nil, err
	}
	if done {
		return body, nil
	}
	if refusal == nil {
		return nil, ErrMiss
	}
	done, err = WaitForPacedProviders(ctx, []PacedProvider{{Index: 0, Until: refusal.Until}}, probe)
	if err != nil {
		return nil, err
	}
	if !done {
		return nil, ErrMiss
	}
	return body, nil
}

package txsource

import (
	"context"
	"errors"
	"fmt"
	"time"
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
		return p.observeTxInfo(txid, body), nil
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
	return p.observeTxInfo(txid, body), nil
}

// FetchWhatsOnChainTxInfoWaitingCooldown is FetchWhatsOnChainTxInfo for the
// status probe. It waits for a 429 hold only when the hold ends within one
// configured minimum cool-down from now. At most two minimum cool-downs are
// waited in one call. requestTimeout bounds each HTTP request, not those
// waits; a non-positive value leaves the request context unchanged.
func (p *Providers) FetchWhatsOnChainTxInfoWaitingCooldown(ctx context.Context, txid, baseOverride string, requestTimeout time.Duration) ([]byte, error) {
	if p == nil || p.woc == nil {
		return nil, ErrMiss
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ValidTxid(txid) {
		return nil, fmt.Errorf("%w: txid is not 64 lowercase hex characters", ErrMiss)
	}

	minimum := p.woc.gate.cooldownMinimum()
	var cooldownWaited time.Duration
	for {
		requestCtx, cancel := ctx, func() {}
		if requestTimeout > 0 {
			requestCtx, cancel = context.WithTimeout(ctx, requestTimeout)
		}
		body, err := p.woc.fetchTxInfo(requestCtx, baseOverride, txid)
		cancel()
		if err == nil {
			return p.observeTxInfo(txid, body), nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}

		refusal := cooldownRefusalFrom(err)
		if refusal == nil && errors.Is(err, ErrMiss) {
			// A 429 starts the hold while returning the historical ErrMiss.
			refusal = p.woc.gate.cooldownRefusal(p.woc.name, time.Now())
		}
		if refusal == nil {
			return nil, err
		}
		if refusal.DailyCap || !refusal.Cooldown {
			if refusal.DailyCap {
				return nil, err
			}
			if waitErr := waitUntil(ctx, refusal.Until); waitErr != nil {
				return nil, waitErr
			}
			continue
		}

		waited, waitErr := WaitCooldownWithinBound(ctx, refusal.Until, minimum, &cooldownWaited)
		if waitErr != nil {
			return nil, waitErr
		}
		if !waited {
			return nil, err
		}
	}
}

// WaitCooldownWithinBound waits out a 429 hold that ends at until, but only
// when it ends within one minimum cool-down from now and the call's
// cool-down waits, *waited plus this one, stay within two minimum
// cool-downs. Outside that bound it reports false without waiting. After a
// wait it adds the wait to *waited. ctx ending returns ctx's error.
func WaitCooldownWithinBound(ctx context.Context, until time.Time, minimum time.Duration, waited *time.Duration) (bool, error) {
	now := time.Now()
	delay := max(until.Sub(now), 0)
	if until.After(now.Add(minimum)) || *waited+delay > 2*minimum {
		return false, nil
	}
	if err := waitUntil(ctx, until); err != nil {
		return false, err
	}
	*waited += delay
	return true, nil
}

func cooldownRefusalFrom(err error) *GateRefusal {
	var refusal *GateRefusal
	if errors.As(err, &refusal) {
		return refusal
	}
	return nil
}

func waitUntil(ctx context.Context, until time.Time) error {
	delay := time.Until(until)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// SetTxInfoObserver supplies a function that sees every WhatsOnChain tx-info
// record these providers return, with the queried txid. It only observes;
// no lookup's result changes. Set it once, before any request; only offline
// recovery's status check sets it.
func (p *Providers) SetTxInfoObserver(observe func(txid string, body []byte)) {
	if p != nil {
		p.txInfoObserver = observe
	}
}

func (p *Providers) observeTxInfo(txid string, body []byte) []byte {
	if p.txInfoObserver != nil {
		p.txInfoObserver(txid, body)
	}
	return body
}

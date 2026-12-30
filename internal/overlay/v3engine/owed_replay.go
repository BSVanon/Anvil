package v3engine

import (
	"context"
	"errors"
	"slices"
	"sync"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type owedFlight struct {
	passed sync.Map // vouts whose final primary check has started
}

func (c *owedCompletion) coversRemoval(topic string, point *transaction.Outpoint) bool {
	pair := storage.OwedPair{Topic: topic, Txid: point.Txid}
	// Keep the active flight visible until after this check, even if it
	// finishes between reading the debt and observing the replay position.
	c.submitMu.Lock()
	defer c.submitMu.Unlock()
	record, err := c.store.ReadOwed(pair)
	if err != nil || record == nil || !slices.Contains(record.Vouts, point.Index) {
		return false
	}
	if flight, ok := c.active.Load(pair); ok {
		_, passed := flight.(*owedFlight).passed.Load(point.Index)
		return !passed
	}
	return true
}

type owedLookup struct {
	name string
	engine.LookupService
}

const (
	abandonMissingBEEF    = storage.AbandonmentMissingBEEF
	abandonUnreadableBEEF = storage.AbandonmentUnreadableBEEF
	abandonInvalidVout    = "invalid_admission_vout"
	abandonDeclaredEvent  = "bad_declared_event"
)

func (c *owedCompletion) replayOutputs(ctx context.Context, pair storage.OwedPair, record *storage.OwedRecord, services []owedLookup, flight *owedFlight, repair bool) (_ []*transaction.Outpoint, resultErr error) {
	var children []*transaction.Outpoint
	var attemptErr error
	attempt := owedReplayAttempt{
		record: record, repair: repair,
		failures: owedFailures{history: record.Failures, now: completionAttemptTime(ctx)},
	}
	ctx = declaredlookup.WithCompletionDamageTracking(ctx)
	defer func() {
		if attempt.failures.dirty {
			resultErr = errors.Join(resultErr, c.store.SaveOwedLookupFailures(pair, attempt.failures.history))
		}
	}()
	var admission struct {
		beef    []byte
		outputs int
	}
	loadAdmission := sync.OnceValue(func() error {
		var err error
		admission.beef, admission.outputs, err = c.store.CompletionAdmission(&pair.Txid)
		return err
	})
	declared := c.coord.services[pair.Topic]
	for _, vout := range record.Vouts {
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(attemptErr, err)
		}
		point := &transaction.Outpoint{Txid: pair.Txid, Index: vout}
		present, spent, _, err := c.store.CompletionOutput(pair.Topic, point)
		if storage.IsDamagedCompletionOutput(err) {
			attemptErr = errors.Join(attemptErr, c.abandonAdmission(pair, record, point, storage.AbandonmentDamagedOutput))
			continue
		}
		if err != nil {
			attemptErr = errors.Join(attemptErr, err)
			continue
		}
		if !present {
			flight.passed.Store(vout, true)
			err := c.correctOutput(ctx, pair, point, services, false, nil, &attempt)
			if err == nil {
				err = c.confirmSkipped(pair, record, point)
			}
			attemptErr = errors.Join(attemptErr, err)
			continue
		}

		admissionAttempted := false
		confirmSpent := false
		var payloadErr error
		for _, service := range services {
			isDeclared := declared != nil && declared.CompletionServiceName() == service.name
			if spent && !retainsSpent(service.LookupService) {
				confirmSpent = confirmSpent || isDeclared
				continue
			}
			if abandonedLookup(record, vout, service.name) {
				if isDeclared {
					attemptErr = errors.Join(attemptErr, c.confirmSkipped(pair, record, point))
					if attempt.abandonedDamage(vout, service.name) {
						attemptErr = errors.Join(attemptErr, declared.ConfirmDamagedCompletionRecord(point))
					}
				}
				continue
			}
			err := loadAdmission()
			class := ""
			switch {
			case errors.Is(err, storage.ErrUnreadableCompletionBEEF):
				class = abandonUnreadableBEEF
			case err != nil:
				payloadErr = err
			case len(admission.beef) == 0 && record.BootSweep:
				class = storage.AbandonmentLegacyWithoutBEEF
			case len(admission.beef) == 0:
				class = abandonMissingBEEF
			case uint64(vout) >= uint64(admission.outputs):
				class = abandonInvalidVout
			}
			if class != "" {
				payloadErr = c.abandonAdmission(pair, record, point, class)
				break
			}
			if payloadErr != nil {
				break
			}
			admissionAttempted = true
			err = c.call(ctx, func() error {
				return service.OutputAdmittedByTopic(c.checkReplayAdmission(ctx, pair, point), &engine.OutputAdmittedByTopic{Topic: pair.Topic, OutputIndex: vout, AtomicBEEF: admission.beef})
			})
			attemptErr = errors.Join(attemptErr, c.disposition(ctx, pair, point, service.name, err, &attempt, false))
		}
		attemptErr = errors.Join(attemptErr, payloadErr)
		if err := ctx.Err(); err != nil && !admissionAttempted {
			return nil, errors.Join(attemptErr, err)
		}
		flight.passed.Store(vout, true)
		present, err = c.recheckOutput(ctx, pair, point, services, admissionAttempted, &attempt)
		if storage.IsDamagedCompletionOutput(err) {
			err = c.abandonAdmission(pair, record, point, storage.AbandonmentDamagedOutput)
		}
		if err == nil && confirmSpent {
			err = c.confirmSkipped(pair, record, point)
		}
		attemptErr = errors.Join(attemptErr, err)
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(attemptErr, err)
		}
		if present {
			children = append(children, point)
		}
	}
	return children, attemptErr
}

func abandonedLookup(record *storage.OwedRecord, vout uint32, name string) bool {
	return slices.ContainsFunc(record.Abandoned, func(failure storage.AbandonedLookup) bool {
		return failure.ErrorClass != storage.AbandonmentUnreadableSpendBEEF &&
			failure.Vout == vout && (failure.Service == "" || failure.Service == name)
	})
}

func (c *owedCompletion) confirmSkipped(pair storage.OwedPair, record *storage.OwedRecord, point *transaction.Outpoint) error {
	if service := c.coord.services[pair.Topic]; service != nil && record.Intent != nil {
		return service.ConfirmTransition(point, false, &pair.Txid, *record.Intent)
	}
	return nil
}

func (c *owedCompletion) abandonAdmission(pair storage.OwedPair, record *storage.OwedRecord, point *transaction.Outpoint, class string) error {
	if err := c.abandonLookup(pair, point, "", class); err != nil {
		return err
	}
	return c.confirmSkipped(pair, record, point)
}

func (c *owedCompletion) abandonLookup(pair storage.OwedPair, point *transaction.Outpoint, service, class string) error {
	return c.abandonLookupFailure(pair, point, service, class, false)
}

func (c *owedCompletion) abandonLookupFailure(pair storage.OwedPair, point *transaction.Outpoint, service, class string, correction bool) error {
	added, err := c.recordAbandonedLookup(pair, storage.AbandonedLookup{Vout: point.Index, Service: service, ErrorClass: class, Correction: correction})
	return c.reportAbandonment(class, added, err)
}

func (c *owedCompletion) recordAbandonedLookup(pair storage.OwedPair, failure storage.AbandonedLookup) (bool, error) {
	var guard func(func() error) error
	if declared := c.coord.services[pair.Topic]; declared != nil && (failure.Service == "" || failure.Service == declared.CompletionServiceName()) {
		guard = declared.WithCompletionAvailable
	}
	return c.store.AbandonLookupGuarded(pair, failure, guard)
}

func (c *owedCompletion) dropUndecodable(eng *engine.Engine, pair storage.OwedPair) error {
	c.submitMu.Lock()
	defer c.submitMu.Unlock()
	if c.submitting[pair] != 0 {
		return ErrCompletionBusy
	}
	var retire func() error
	if declared := c.coord.services[pair.Topic]; declared != nil {
		retire = func() error { return declared.ReconcileUndecodableAttempt(pair.Txid) }
	}
	drop := c.store.DropUndecodableOwed
	if c.missingDeclaredLookup(eng, pair.Topic) {
		drop = c.store.DropUndecodableOwedWithoutDeclaredCoverage
	}
	added, err := drop(pair, retire)
	return c.reportAbandonment(storage.AbandonmentUndecodable, added, err)
}

func (c *owedCompletion) reportAbandonment(class string, added bool, err error) error {
	if err == nil && added && class != storage.AbandonmentLegacyWithoutBEEF {
		c.logger.Warn("overlay completion abandoned", "error_class", class)
	}
	return err
}

// Recheck under the discovery index write lock. If a deletion already won,
// the primary row is either spent or missing. A later deletion takes the
// same lock and removes any row written by this admission.
func (c *owedCompletion) checkReplayAdmission(ctx context.Context, pair storage.OwedPair, point *transaction.Outpoint) context.Context {
	return overlayctx.WithReplayAdmissionCheck(ctx, func() (bool, error) {
		present, spent, _, err := c.store.CompletionOutput(pair.Topic, point)
		return present && !spent, err
	})
}

package v3engine

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/errclass"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type unrecoverableAbandonment string

func (class unrecoverableAbandonment) Error() string      { return string(class) }
func (class unrecoverableAbandonment) ErrorClass() string { return string(class) }

const (
	errAbandonedServiceMissing   unrecoverableAbandonment = "abandoned_lookup_unregistered"
	errAbandonedAdmissionMissing unrecoverableAbandonment = abandonMissingBEEF
	errAbandonedAdmissionInvalid unrecoverableAbandonment = abandonUnreadableBEEF
	errAbandonedVoutInvalid      unrecoverableAbandonment = abandonInvalidVout
	errAbandonedDeclaredEvent    unrecoverableAbandonment = abandonDeclaredEvent
)

func owedLookups(eng *engine.Engine) []owedLookup {
	var services []owedLookup
	for name := range eng.ListLookupServiceProviders() {
		if service, ok := eng.GetLookupService(name); ok {
			services = append(services, owedLookup{name, service})
		}
	}
	return services
}

// RepairOverlayCompletion makes one operator pass over the debt and the
// existing abandonments. Entries created by this pass wait for the next pass.
func RepairOverlayCompletion(ctx context.Context, eng *engine.Engine) error {
	c := completionFor(eng)
	if c == nil {
		return errors.New("overlay completion repair unavailable")
	}
	if !c.retryMu.TryLock() {
		return overlayctx.ErrCompletionRepairBusy
	}
	defer c.retryMu.Unlock()
	entries, listErr := c.store.Abandonments()
	if listErr != nil {
		// Reconcile a damaged history before taking the repair snapshot.
		// An I/O failure must not prevent independent debt from being tried.
		if err := c.store.RepairAbandonmentBookkeeping(); err == nil {
			entries, listErr = c.store.Abandonments()
		}
	}
	pairs, scanErr := c.store.OwedPairs(ctx)
	for _, pair := range pairs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.logFailure(c.completeOwed(ctx, eng, pair, false, true))
	}
	bookkeepingErr := c.store.RepairAbandonmentBookkeeping()
	services := owedLookups(eng)
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.logFailure(c.retryAbandonment(ctx, entry, services))
	}
	return errors.Join(scanErr, bookkeepingErr, listErr, ctx.Err())
}

func (c *owedCompletion) retryAbandonment(ctx context.Context, entry storage.Abandonment, services []owedLookup) error {
	if storage.IsPrimaryDamageClass(entry.ErrorClass) || entry.ErrorClass == storage.AbandonmentBookkeepingReset ||
		entry.ErrorClass == storage.AbandonmentLegacyWithoutBEEF {
		return nil
	}
	pair := entry.OwedPair
	if err := c.checkDeclaredLookup(pair.Topic, services); err != nil {
		return err
	}
	flight := new(owedFlight)
	if _, busy := c.active.LoadOrStore(pair, flight); busy {
		return ErrCompletionBusy
	}
	defer func() {
		c.submitMu.Lock()
		defer c.submitMu.Unlock()
		c.active.Delete(pair)
	}()
	record, err := c.readIdleOwed(pair)
	if err != nil {
		return err
	}
	// Completion retires the original attempt's transitions before clearing
	// its debt. Repair then restores only the lookup index. It runs no
	// admission quota checks and the lookup accounts its encoded index bytes.
	if record != nil {
		return ErrCompletionBusy
	}
	var points []transaction.Outpoint
	if entry.Vout != nil {
		points = append(points, transaction.Outpoint{Txid: pair.Txid, Index: *entry.Vout})
	} else {
		outputs, err := c.store.FindOutputsForTransaction(ctx, &pair.Txid, false)
		if err != nil {
			return err
		}
		for _, output := range outputs {
			if output.Topic == pair.Topic {
				points = append(points, output.Outpoint)
			}
		}
	}
	replay := context.WithValue(replayCancellation{ctx}, owedReplayKey{}, true)
	for i := range points {
		err := c.restoreAbandonedOutput(replay, pair, &points[i], entry.Service, services, flight)
		if err == nil {
			continue
		}
		class, unrecoverable := err.(unrecoverableAbandonment)
		if !unrecoverable {
			return err
		}
		if err := c.store.ResolveAbandonment(entry); err != nil {
			return err
		}
		c.logger.Warn("overlay completion abandonment unrecoverable", "error_class", errclass.ErrorClass(class))
		return nil
	}
	return c.store.ResolveAbandonment(entry)
}

func (c *owedCompletion) restoreAbandonedOutput(ctx context.Context, pair storage.OwedPair, point *transaction.Outpoint, name string, services []owedLookup, flight *owedFlight) error {
	present, spent, _, err := c.store.CompletionOutput(pair.Topic, point)
	if err != nil || !present {
		return err
	}
	var beef []byte
	var result error
	var terminal unrecoverableAbandonment
	matched := name == ""
	for _, service := range services {
		if name != "" && name != service.name {
			continue
		}
		matched = true
		if spent && !retainsSpent(service.LookupService) {
			continue
		}
		if beef == nil {
			var outputs int
			beef, outputs, err = c.store.CompletionAdmission(&pair.Txid)
			if errors.Is(err, storage.ErrUnreadableCompletionBEEF) {
				return errAbandonedAdmissionInvalid
			}
			if err != nil {
				return err
			}
			if len(beef) == 0 {
				return errAbandonedAdmissionMissing
			}
			if uint64(point.Index) >= uint64(outputs) {
				return errAbandonedVoutInvalid
			}
		}
		err := c.call(ctx, func() error {
			return service.OutputAdmittedByTopic(c.checkReplayAdmission(ctx, pair, point), &engine.OutputAdmittedByTopic{Topic: pair.Topic, OutputIndex: point.Index, AtomicBEEF: beef})
		})
		if !transientLookupError(err) {
			if declaredlookup.IsDamagedCompletionRecord(err) {
				terminal, err = unrecoverableAbandonment(storage.AbandonmentDamagedDeclared), nil
			} else if declaredlookup.IsBadCompletionEvent(err) {
				terminal, err = errAbandonedDeclaredEvent, nil
			} else if class := terminalDecodeClass(err); class != "" {
				terminal, err = unrecoverableAbandonment(class), nil
			}
		}
		flight.passed.Store(point.Index, true)
		_, correction := c.recheckOutput(ctx, pair, point, []owedLookup{service}, true, nil)
		if declaredlookup.IsDamagedCompletionRecord(correction) {
			terminal, correction = unrecoverableAbandonment(storage.AbandonmentDamagedDeclared), nil
		}
		result = errors.Join(result, err, correction)
	}
	if !matched {
		return errAbandonedServiceMissing
	}
	if err := errors.Join(result, ctx.Err()); err != nil {
		return err
	}
	if terminal != "" {
		return terminal
	}
	return nil
}

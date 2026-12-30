package v3engine

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type owedAttemptTime struct{}

func completionAttemptTime(ctx context.Context) time.Time {
	if now, ok := ctx.Value(owedAttemptTime{}).(time.Time); ok {
		return now
	}
	return time.Now()
}

func terminalDecodeClass(err error) string {
	switch {
	case errors.Is(err, lookupguard.ErrAdmissionBEEF),
		errors.Is(err, lookupguard.ErrAdmissionVout),
		errors.Is(err, lookupguard.ErrAdmissionScript):
		return errclass.ErrorClass(err)
	default:
		return ""
	}
}

func transientLookupError(err error) bool {
	return errors.Is(err, storage.ErrRead) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) || declaredlookup.IsCompletionServiceFailed(err)
}

type owedFailures struct {
	history []storage.OwedLookupFailure
	now     time.Time
	dirty   bool
}

func (f *owedFailures) observe(vout uint32, service, class string) string {
	i := slices.IndexFunc(f.history, func(entry storage.OwedLookupFailure) bool {
		return entry.Vout == vout && entry.Service == service && !entry.Correction
	})
	if class == "" {
		if i >= 0 {
			f.history = slices.Delete(f.history, i, i+1)
			f.dirty = true
		}
		return ""
	}
	f.dirty = true
	failure := storage.OwedLookupFailure{
		AbandonedLookup: storage.AbandonedLookup{Vout: vout, Service: service, ErrorClass: class},
		First:           f.now,
		Count:           1,
	}
	switch {
	case i < 0:
		f.history = append(f.history, failure)
	case f.history[i].ErrorClass != class || f.now.Before(f.history[i].First):
		f.history[i] = failure
	default:
		failure = f.history[i]
		failure.Count = min(8, failure.Count+1)
		f.history[i] = failure
	}
	if failure.Count >= 8 && f.now.Sub(failure.First) >= 24*time.Hour {
		return class
	}
	return ""
}

type owedReplayAttempt struct {
	record   *storage.OwedRecord
	failures owedFailures
	repair   bool
}

func (a *owedReplayAttempt) abandonedDamage(vout uint32, service string) bool {
	return slices.ContainsFunc(a.record.Abandoned, func(entry storage.AbandonedLookup) bool {
		return entry.Vout == vout && entry.Service == service && entry.ErrorClass == storage.AbandonmentDamagedDeclared
	})
}

func (a *owedReplayAttempt) abandonedCorrection(vout uint32, service string) bool {
	return slices.ContainsFunc(a.record.Abandoned, func(entry storage.AbandonedLookup) bool {
		return entry.Vout == vout && entry.Service == service && entry.Correction &&
			entry.ErrorClass == storage.AbandonmentDamagedDeclared
	})
}

func (c *owedCompletion) disposition(ctx context.Context, pair storage.OwedPair, point *transaction.Outpoint, name string, err error, attempt *owedReplayAttempt, correction bool) error {
	if transientLookupError(err) {
		return err
	}
	declared := c.coord.services[pair.Topic]
	isDeclared := declared != nil && declared.CompletionServiceName() == name
	class := ""
	switch {
	case isDeclared && declaredlookup.IsDamagedCompletionRecord(err):
		class = storage.AbandonmentDamagedDeclared
	case correction:
		// Revision 3.4: keep removal work owed so it can clear the stale row.
		return err
	case isDeclared && declaredlookup.IsBadCompletionEvent(err):
		class = abandonDeclaredEvent
	default:
		class = terminalDecodeClass(err)
	}
	if class == "" && ctx.Err() == nil {
		retryClass := errclass.ErrorClass(err)
		class = attempt.failures.observe(point.Index, name, retryClass)
		if attempt.repair {
			class = retryClass
		}
	}
	if class == "" {
		return err
	}
	if err := c.abandonLookupFailure(pair, point, name, class, correction); err != nil {
		return err
	}
	if !correction {
		attempt.failures.observe(point.Index, name, "")
	}
	if !isDeclared {
		return nil
	}
	if class == storage.AbandonmentDamagedDeclared {
		if err := declared.ConfirmDamagedCompletionRecord(point); err != nil {
			return err
		}
	}
	return c.confirmSkipped(pair, attempt.record, point)
}

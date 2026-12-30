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

func retryableLookupClass(err error) string {
	if transientLookupError(err) {
		return ""
	}
	return errclass.ErrorClass(err)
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
		return entry.Vout == vout && entry.Service == service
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

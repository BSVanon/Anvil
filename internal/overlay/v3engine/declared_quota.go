package v3engine

import (
	"errors"
	"log/slog"
	"sync"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
)

// ErrDeclaredStorageFull is returned when a declared topic's stored outputs
// already hold overlay.topic_max_bytes, counted as BEEF bytes plus the allowance
// for each stored output's record and indexes (TopicSize.Charged). The check is `>=` and is not
// serialized with the write, so submits racing it can each overshoot by one
// transaction.
var ErrDeclaredStorageFull = errors.New("declared topic stored-bytes quota exceeded")

type declaredStorageFullError struct{ topic string }

func (e *declaredStorageFullError) Error() string { return ErrDeclaredStorageFull.Error() }
func (e *declaredStorageFullError) Unwrap() error { return ErrDeclaredStorageFull }

// storedBytesAdmission refuses new admissions to a declared topic once its
// stored bytes (TopicSize.Charged) reach quota. It also runs the declared index's own check.
// Nothing already stored is touched. A topic whose counter is not built yet is
// admitted, since boot builds the counter before the node serves.
func storedBytesAdmission(store *anvilstorage.Storage, topic string, quota int64, warnPercent int, logger *slog.Logger, inner func() error) func() error {
	if logger == nil {
		logger = slog.Default()
	}
	if warnPercent < 50 || warnPercent > 99 {
		warnPercent = 80
	}
	var warning struct {
		sync.Mutex
		armed bool
	}
	observeSize := func(size anvilstorage.TopicSize) {
		usedPercent := health.TopicQuota{Counted: true, Bytes: size.Bytes, ChargedBytes: size.Charged(), QuotaBytes: quota}.UsedPercent()
		warning.Lock()
		logWarning := false
		if usedPercent < warnPercent {
			warning.armed = false
		} else if !warning.armed {
			warning.armed = true
			logWarning = true
		}
		warning.Unlock()
		if logWarning {
			logger.Warn("declared topic storage near quota", "topic", topic, "used_percent", usedPercent)
		}
	}
	if quota > 0 {
		store.SetTopicSizeObserver(topic, observeSize)
	}
	return func() error {
		if err := inner(); err != nil {
			return err
		}
		if quota <= 0 {
			return nil
		}
		size, ok, err := store.TopicStoredSize(topic)
		if err != nil {
			return err
		}
		if !ok {
			warning.Lock()
			warning.armed = false
			warning.Unlock()
			return nil
		}
		observeSize(size)
		if size.Charged() >= uint64(quota) {
			return &declaredStorageFullError{topic: topic}
		}
		return nil
	}
}

// DeclaredTopicQuotas reads each declared topic's stored size against quota. A
// topic that cannot be read is reported as not counted.
func DeclaredTopicQuotas(store *anvilstorage.Storage, managers []string, quota int64) []health.TopicQuota {
	return declaredTopicQuotas(store, managers, quota, nil)
}

// DeclaredTopicQuotasWithRefusals adds the two independent admission-refusal
// counters to the stored-size report. Services are keyed by manager name.
func DeclaredTopicQuotasWithRefusals(store *anvilstorage.Storage, managers []string, quota int64, services map[string]*declaredlookup.LookupService) []health.TopicQuota {
	return declaredTopicQuotas(store, managers, quota, services)
}

func declaredTopicQuotas(store *anvilstorage.Storage, managers []string, quota int64, services map[string]*declaredlookup.LookupService) []health.TopicQuota {
	out := make([]health.TopicQuota, 0, len(managers))
	for _, topic := range managers {
		item := health.TopicQuota{Topic: topic, QuotaBytes: quota}
		if service := services[topic]; service != nil {
			item.IndexQuotaRefusals = service.QuotaRefusals()
			item.StoredBytesRefusals = service.StoredBytesRefusals()
		}
		if store != nil {
			if size, ok, err := store.TopicStoredSize(topic); err == nil && ok {
				item.Counted, item.Outputs, item.Bytes, item.ChargedBytes, item.LegacyOutputs = true, size.Outputs, size.Bytes, size.Charged(), size.LegacyOutputs(topic)
			}
		}
		out = append(out, item)
	}
	return out
}

package v3engine

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/slap"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const declaredLookupInitCode = "lookup_init_failed"

var newDeclaredLookup = declaredlookup.New

type builtinSpec struct {
	lookup  string
	manager func(*Config, *slog.Logger) engine.TopicManager
	service func(*Config) (engine.LookupService, error)
}

var canonicalBuiltins = map[string]builtinSpec{
	topics.UHRPTopicName: {topics.UHRPLookupServiceName, func(cfg *Config, logger *slog.Logger) engine.TopicManager {
		return topics.UHRPCanonicalWith(logger, !cfg.UHRPLegacyRefuse)
	}, func(cfg *Config) (engine.LookupService, error) {
		return lookups.NewUHRPLookupService(cfg.LookupDB), nil
	}},
	topics.UMPTopicName: {topics.UMPLookupServiceName, func(_ *Config, logger *slog.Logger) engine.TopicManager {
		return topics.UMPCanonical(logger)
	}, func(cfg *Config) (engine.LookupService, error) { return lookups.NewUMPLookupService(cfg.LookupDB), nil }},
	topics.IdentityTopicName: {topics.IdentityLookupServiceName, func(_ *Config, logger *slog.Logger) engine.TopicManager {
		return topics.IdentityCanonical(logger)
	}, func(cfg *Config) (engine.LookupService, error) {
		if cfg.IdentityLookup != nil {
			if err := cfg.IdentityLookup.ValidateDatabase(cfg.Storage, cfg.LookupDB); err != nil {
				return nil, err
			}
			return cfg.IdentityLookup, nil
		}
		return lookups.NewIdentityLookupService(cfg.Storage, cfg.LookupDB)
	}},
	topics.KVStoreTopicName: {topics.KVStoreLookupServiceName, func(_ *Config, logger *slog.Logger) engine.TopicManager {
		return topics.KVStoreCanonical(logger)
	}, func(cfg *Config) (engine.LookupService, error) {
		return lookups.NewKVStoreLookupService(cfg.LookupDB), nil
	}},
	topics.MessageBoxTopicName: {topics.MessageBoxLookupServiceName, func(_ *Config, logger *slog.Logger) engine.TopicManager {
		return topics.MessageBoxCanonical(logger)
	}, func(cfg *Config) (engine.LookupService, error) {
		service := lookups.NewMessageBoxLookupService(cfg.LookupDB)
		if cfg.OnMessageBoxLookup != nil {
			cfg.OnMessageBoxLookup(service)
		}
		return service, nil
	}},
}

func builtinLookupName(topic string) string {
	switch topic {
	case ship.Topic:
		return ship.Service
	case slap.Topic:
		return slap.Service
	default:
		return canonicalBuiltins[topic].lookup
	}
}

// BuiltinTopicEnabled reports whether engine startup will register the built-in manager.
func BuiltinTopicEnabled(requested []string, name string) bool {
	return slices.Contains(configuredBuiltinTopics(requested), name)
}

func configuredBuiltinTopics(requested []string) []string {
	if requested == nil { // preserve library callers' historic all-builtins behavior.
		return []string{topics.UHRPTopicName, topics.UMPTopicName, topics.IdentityTopicName, topics.KVStoreTopicName, topics.MessageBoxTopicName}
	}
	return requested
}

func addConfiguredTopics(cfg *Config, logger *slog.Logger, managers map[string]engine.TopicManager, services map[string]engine.LookupService) error {
	for _, name := range configuredBuiltinTopics(cfg.BuiltinTopics) {
		constructor, ok := canonicalBuiltins[name]
		if !ok {
			return fmt.Errorf("v3engine: invalid built-in topic %q", name)
		}
		service, err := constructor.service(cfg)
		if err != nil {
			return err
		}
		managers[name] = constructor.manager(cfg, logger)
		services[constructor.lookup] = service
	}
	if cfg.DeclaredDir == "" {
		return nil
	}
	if err := os.MkdirAll(cfg.DeclaredDir, 0o750); err != nil {
		return fmt.Errorf("v3engine: create declarations directory: %w", err)
	}
	reserved := ReservedTopicNames()
	loaded, refused := declared.LoadDir(cfg.DeclaredDir, reserved)
	if len(cfg.SeedRefused) != 0 {
		accepted := loaded[:0]
		for _, item := range loaded {
			seedRefusal := -1
			for i := range cfg.SeedRefused {
				candidate := cfg.SeedRefused[i]
				if candidate.File == item.File && candidate.Fingerprint == item.Fingerprint {
					seedRefusal = i
					break
				}
			}
			if seedRefusal < 0 {
				accepted = append(accepted, item)
				continue
			}
			refused = append(refused, cfg.SeedRefused[seedRefusal])
		}
		loaded = accepted
	}
	accepted := make([]declared.Loaded, 0, len(loaded))
	declaredServices := make(map[string]*declaredlookup.LookupService, len(loaded))
	reindexSuggested := make(map[string]bool, len(loaded))
	for _, item := range loaded {
		manager := admission.NewTopicManager(item.Decl, logger)
		namespace := DeclaredNamespace(item.Decl.Manager, item.Fingerprint)
		invalidated, err := invalidateRestoredDeclaredCoverage(cfg, item)
		if err != nil {
			logger.Warn("declared topic refused", "code", declaredLookupInitCode)
			refused = append(refused, declared.Refused{File: item.File, Fingerprint: item.Fingerprint, Code: declared.Code(declaredLookupInitCode), Message: "declared index cannot be opened"})
			continue
		}
		service, err := newDeclaredLookup(item.Decl, cfg.LookupDB, manager, declaredlookup.Options{
			Namespace: namespace, TopicMaxBytes: cfg.TopicMaxBytes,
			AdmissionTime: cfg.Storage.StoredOutputAdmissionTime,
			Sidecars:      cfg.Sidecars, Storage: cfg.Storage,
		})
		if err != nil {
			logger.Warn("declared topic refused", "code", declaredLookupInitCode)
			refused = append(refused, declared.Refused{File: item.File, Fingerprint: item.Fingerprint, Code: declared.Code(declaredLookupInitCode), Message: "declared index cannot be opened"})
			continue
		}
		admit := service.CheckAdmission
		if cfg.Storage != nil {
			started := time.Now()
			if size, err := cfg.Storage.RebuildTopicSize(context.Background(), item.Decl.Manager); err != nil {
				logger.Warn("declared topic size cannot be counted", "error_class", errclass.ErrorClass(err))
			} else {
				logger.Info("declared topic size counted", "records", size.Outputs, "bytes", size.Bytes, "duration_ms", time.Since(started).Milliseconds())
			}
			admit = storedBytesAdmission(cfg.Storage, item.Decl.Manager, cfg.TopicMaxBytes, cfg.TopicQuotaWarnPercent, logger, service.CheckAdmission)
		}
		manager.SetAdmissionCheck(admit)
		manager.SetNetworkCheck(cfg.NetworkCheck)
		manager.SetSidecar(cfg.Sidecars)
		// New has not published the engine yet. Reindex clears the index and
		// its intents, so it must finish before any writer can use the engine.
		if !rebuildUnknownDeclaredCoverage(context.Background(), cfg, logger, item, service) {
			reindexSuggested[item.Decl.Manager] = true
		} else if dirty, err := service.IsDirty(); err != nil || dirty {
			reindexSuggested[item.Decl.Manager] = true
			logger.Warn("declared topic index needs reindexing", "code", "declared_reindex_required")
		} else if invalidated {
			if err := cfg.Storage.ClearDeclaredCoverageInvalidation(item.Decl.Manager); err != nil {
				logger.Warn("declared coverage invalidation cleanup failed", "code", "declared_coverage_cleanup_failed")
			}
		}
		managers[item.Decl.Manager] = manager
		services[item.Decl.Service] = service
		declaredServices[item.Decl.Service] = service
		if maximum := item.Decl.Admission.MaxTxBEEFBytes; maximum != nil {
			if cfg.declaredBEEFCaps == nil {
				cfg.declaredBEEFCaps = make(map[string]uint64)
			}
			cfg.declaredBEEFCaps[item.Decl.Manager] = *maximum
		}
		accepted = append(accepted, item)
	}
	for _, refusal := range refused {
		logger.Warn("declared topic refused", "code", declared.RefusalLogCode(refusal.Code))
	}
	if cfg.OnDeclaredLoad != nil {
		cfg.OnDeclaredLoad(accepted, refused, declaredServices, reindexSuggested)
	}
	return nil
}

func invalidateRestoredDeclaredCoverage(cfg *Config, item declared.Loaded) (bool, error) {
	var invalidated bool
	if cfg.Storage != nil {
		var err error
		invalidated, err = cfg.Storage.DeclaredCoverageInvalidated(item.Decl.Manager)
		if err != nil {
			return false, err
		}
	}
	keep := item.Fingerprint
	if invalidated {
		keep = ""
	}
	return invalidated, InvalidateDeclaredNamespaceCompletions(cfg.LookupDB, item.Decl.Manager, keep)
}

func canDeclareOwedTopic(topic string) bool {
	return declared.IsManagerName(topic) && !slices.Contains(ReservedTopicNames(), topic)
}

func (c *owedCompletion) missingDeclaredLookup(eng *engine.Engine, topic string) bool {
	return c.unregisteredOwedLookup(topic, eng.HasLookupService) == errDeclaredLookupUnavailable ||
		c.coord.services[topic] == nil && canDeclareOwedTopic(topic)
}

func (c *owedCompletion) unregisteredOwedLookup(topic string, registered func(string) bool) error {
	if name := builtinLookupName(topic); name != "" && !registered(name) {
		return errBuiltinLookupUnavailable
	}
	if declaredService := c.coord.services[topic]; declaredService != nil {
		if !registered(declaredService.CompletionServiceName()) {
			return errDeclaredLookupUnavailable
		}
	}
	return nil
}

func (c *owedCompletion) checkOwedLookup(topic string, services []owedLookup) error {
	if err := c.unregisteredOwedLookup(topic, func(name string) bool {
		return slices.ContainsFunc(services, func(service owedLookup) bool { return service.name == name })
	}); err != nil || c.coord.services[topic] != nil {
		return err
	}
	if !canDeclareOwedTopic(topic) {
		return nil
	}
	// The declaration file may be unreadable or gone. Its persisted namespace
	// still identifies debt belonging to a declared lookup.
	if c.lookupDB != nil {
		iter := c.lookupDB.NewIterator(util.BytesPrefix([]byte(DeclaredManagerNamespace(topic))), nil)
		defer iter.Release()
		if iter.First() {
			return errDeclaredLookupUnavailable
		}
		if err := storage.WrapReadError(iter.Error()); err != nil {
			return err
		}
	}
	// A declaration can exist before its namespace is built. Its filename
	// identifies the topic even if the loader could not read or accept it.
	if c.declarationsDir != "" {
		_, err := os.Lstat(filepath.Join(c.declarationsDir, topic+".json"))
		if !os.IsNotExist(err) {
			return errDeclaredLookupUnavailable
		}
	}
	return nil
}

func rebuildUnknownDeclaredCoverage(ctx context.Context, cfg *Config, logger *slog.Logger, item declared.Loaded, service *declaredlookup.LookupService) bool {
	// Reindex reads stored outputs. Leave owed admissions and their intent
	// records for completion so a rebuild cannot publish them early.
	current, err := service.HasCoverageMarker()
	if cfg.Storage != nil {
		if owed, debtErr := cfg.Storage.HasBootDebt(item.Decl.Manager); debtErr != nil || owed {
			return err == nil && current
		}
	}
	if current {
		// With no debt, boot recovery only leaves unfenced intents. Their
		// dirty namespace needs a rebuild even with a current marker.
		var pending int
		pending, err = service.PendingIntentCount()
		if err == nil {
			dirty, dirtyErr := service.IsDirty()
			if pending == 0 || (dirtyErr == nil && !dirty) {
				return true
			}
			err = dirtyErr
		}
	}
	started := time.Now()
	if err == nil {
		var source *operations.ReindexSource
		source, err = operations.NewReindexSource(cfg.Storage, item.Decl)
		if err == nil {
			err = service.Reindex(ctx, source)
		}
		if err == nil {
			current, err = service.HasCoverageMarker()
		}
	}
	duration := time.Since(started)
	if err != nil || !current {
		logger.Warn("declared topic boot rebuild incomplete", "code", "declared_rebuild_incomplete", "duration_ms", duration.Milliseconds(), "error_class", errclass.ErrorClass(err))
		return false
	}
	if current, err := service.HasCoverageMarker(); err == nil && current {
		logger.Info("declared topic boot rebuild complete", "duration_ms", duration.Milliseconds())
	}
	return true
}

// IsBuiltinTopic reports whether a topic has a compiled-in manager.
func IsBuiltinTopic(topic string) bool {
	_, canonical := canonicalBuiltins[topic]
	return canonical || topic == ship.Topic || topic == slap.Topic
}

// ReservedTopicNames includes every compiled manager and lookup service, even
// a canonical built-in disabled through configuration.
func ReservedTopicNames() []string {
	return []string{
		topics.UHRPTopicName, topics.UHRPLookupServiceName,
		topics.UMPTopicName, topics.UMPLookupServiceName,
		topics.IdentityTopicName, topics.IdentityLookupServiceName,
		topics.KVStoreTopicName, topics.KVStoreLookupServiceName,
		topics.MessageBoxTopicName, topics.MessageBoxLookupServiceName,
		ship.Topic, ship.Service, slap.Topic, slap.Service,
	}
}

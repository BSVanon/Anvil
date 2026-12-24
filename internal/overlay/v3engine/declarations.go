package v3engine

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/syndtr/goleveldb/leveldb"
)

const declaredLookupInitCode = "lookup_init_failed"

var newDeclaredLookup = declaredlookup.New

type builtinSpec struct {
	manager func(*Config, *slog.Logger) engine.TopicManager
	service func(*leveldb.DB) engine.LookupService
}

var canonicalBuiltins = map[string]builtinSpec{
	topics.UHRPTopicName: {func(cfg *Config, logger *slog.Logger) engine.TopicManager {
		return topics.UHRPCanonicalWith(logger, !cfg.UHRPLegacyRefuse)
	}, func(db *leveldb.DB) engine.LookupService { return lookups.NewUHRPLookupService(db) }},
	topics.UMPTopicName:        {func(_ *Config, logger *slog.Logger) engine.TopicManager { return topics.UMPCanonical(logger) }, func(db *leveldb.DB) engine.LookupService { return lookups.NewUMPLookupService(db) }},
	topics.IdentityTopicName:   {func(_ *Config, logger *slog.Logger) engine.TopicManager { return topics.IdentityCanonical(logger) }, func(db *leveldb.DB) engine.LookupService { return lookups.NewIdentityLookupService(db) }},
	topics.KVStoreTopicName:    {func(_ *Config, logger *slog.Logger) engine.TopicManager { return topics.KVStoreCanonical(logger) }, func(db *leveldb.DB) engine.LookupService { return lookups.NewKVStoreLookupService(db) }},
	topics.MessageBoxTopicName: {func(_ *Config, logger *slog.Logger) engine.TopicManager { return topics.MessageBoxCanonical(logger) }, func(db *leveldb.DB) engine.LookupService { return lookups.NewMessageBoxLookupService(db) }},
}

func addConfiguredTopics(cfg *Config, logger *slog.Logger, managers map[string]engine.TopicManager, services map[string]engine.LookupService) error {
	requested := cfg.BuiltinTopics
	if requested == nil { // preserve library callers' historic all-builtins behavior.
		requested = []string{topics.UHRPTopicName, topics.UMPTopicName, topics.IdentityTopicName, topics.KVStoreTopicName, topics.MessageBoxTopicName}
	}
	for _, name := range requested {
		constructor, ok := canonicalBuiltins[name]
		if !ok {
			return fmt.Errorf("v3engine: invalid built-in topic %q", name)
		}
		manager, service := constructor.manager(cfg, logger), constructor.service(cfg.LookupDB)
		managers[name] = manager
		services[service.GetMetaData().Name] = service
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
		if err := InvalidateDeclaredNamespaceCompletions(cfg.LookupDB, item.Decl.Manager, item.Fingerprint); err != nil {
			logger.Warn("declared topic refused", "manager", item.Decl.Manager, "code", declaredLookupInitCode)
			refused = append(refused, declared.Refused{File: item.File, Fingerprint: item.Fingerprint, Code: declared.Code(declaredLookupInitCode), Message: "declared index cannot be opened"})
			continue
		}
		hasIndex, seekErr := declaredNamespaceHasKeys(cfg.LookupDB, namespace)
		if seekErr != nil {
			logger.Warn("declared topic refused", "manager", item.Decl.Manager, "code", declaredLookupInitCode)
			refused = append(refused, declared.Refused{File: item.File, Fingerprint: item.Fingerprint, Code: declared.Code(declaredLookupInitCode), Message: "declared index cannot be opened"})
			continue
		}
		service, err := newDeclaredLookup(item.Decl, cfg.LookupDB, manager, declaredlookup.Options{
			Namespace: namespace, TopicMaxBytes: cfg.TopicMaxBytes,
			AdmissionTime: cfg.Storage.StoredOutputAdmissionTime,
			Sidecars:      cfg.Sidecars, Storage: cfg.Storage,
		})
		if err != nil {
			logger.Warn("declared topic refused", "manager", item.Decl.Manager, "code", declaredLookupInitCode)
			refused = append(refused, declared.Refused{File: item.File, Fingerprint: item.Fingerprint, Code: declared.Code(declaredLookupInitCode), Message: "declared index cannot be opened"})
			continue
		}
		admit := service.CheckAdmission
		if cfg.Storage != nil {
			started := time.Now()
			if size, err := cfg.Storage.RebuildTopicSize(context.Background(), item.Decl.Manager); err != nil {
				logger.Warn("declared topic size cannot be counted", "manager", item.Decl.Manager)
			} else {
				logger.Info("declared topic size counted", "manager", item.Decl.Manager, "records", size.Outputs, "bytes", size.Bytes, "duration_ms", time.Since(started).Milliseconds())
			}
			admit = storedBytesAdmission(cfg.Storage, item.Decl.Manager, cfg.TopicMaxBytes, cfg.TopicQuotaWarnPercent, logger, service.CheckAdmission)
		}
		manager.SetAdmissionCheck(admit)
		manager.SetNetworkCheck(cfg.NetworkCheck)
		manager.SetSidecar(cfg.Sidecars)
		dirty, stateErr := service.IsDirty()
		complete := false
		if stateErr == nil {
			complete, stateErr = service.IsComplete()
		}
		if stateErr != nil {
			logger.Warn("declared topic reindex check failed", "manager", item.Decl.Manager)
			reindexSuggested[item.Decl.Manager] = true
		} else if dirty {
			reindexSuggested[item.Decl.Manager] = true
			logger.Warn("declared topic index is dirty; run anvil topic reindex", "manager", item.Decl.Manager, "command", "anvil topic reindex "+item.Decl.Manager)
		} else if !complete && cfg.Storage != nil {
			hasOutputs, storageErr := cfg.Storage.HasTopicOutputs(context.Background(), item.Decl.Manager)
			if storageErr != nil {
				logger.Warn("declared topic reindex check failed", "manager", item.Decl.Manager)
				reindexSuggested[item.Decl.Manager] = true
			} else if !hasIndex && !hasOutputs {
				if err := service.MarkComplete(); err != nil {
					reindexSuggested[item.Decl.Manager] = true
					logger.Warn("declared topic completion cannot be recorded", "manager", item.Decl.Manager)
				}
			} else {
				reindexSuggested[item.Decl.Manager] = true
				message := "declared topic index needs a rebuild; run anvil topic reindex"
				if !hasIndex {
					message = "declared topic index is empty; run anvil topic reindex"
				}
				logger.Warn(message, "manager", item.Decl.Manager, "command", "anvil topic reindex "+item.Decl.Manager)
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
	for _, item := range refused {
		logger.Warn("declared topic refused", "file", item.File, "code", item.Code)
	}
	if cfg.OnDeclaredLoad != nil {
		cfg.OnDeclaredLoad(accepted, refused, declaredServices, reindexSuggested)
	}
	return nil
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
		"tm_ship", "ls_ship", "tm_slap", "ls_slap",
	}
}

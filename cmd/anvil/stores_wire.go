package main

import (
	"context"
	"log"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/envelope"
	anvilmsg "github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

func configuredARCClient(cfg *config.Config) *txrelay.ARCClient {
	if !cfg.ARC.Enabled {
		return nil
	}
	return txrelay.NewARCClientFromBroadcastersWithOptions(cfg.ARC.Broadcasters, txrelay.Options{
		RequestTimeout: cfg.Broadcast.RequestTimeoutDuration(), WalkTimeout: cfg.Broadcast.WalkTimeoutDuration(),
		Cooldown: cfg.Broadcast.CooldownDuration(), CooldownSet: true,
	})
}

func (rt *nodeRuntime) wireStores() {
	cfg, logger, migrationStarted := rt.cfg, rt.logger, rt.migrationStarted

	proofDir := filepath.Join(cfg.Node.DataDir, "proofs")
	proofStore, err := spv.NewProofStore(proofDir)
	if err != nil {
		fatalError("proof store open failed. Check node.data_dir", err)
	}
	rt.addCleanup(func() { _ = proofStore.Close() })

	mempool := txrelay.NewMempool()
	arcClient := configuredARCClient(cfg)
	if arcClient != nil {
		log.Printf("broadcasters enabled: %s", arcClient.EndpointSummary())
		if cfg.ARC.SecondaryEnabled {
			log.Printf("deprecated secondary ARC settings in use; prefer [[arc.broadcasters]]")
		}
	}
	broadcaster := txrelay.NewBroadcaster(mempool, arcClient, logger)

	envDir := filepath.Join(cfg.Node.DataDir, "envelopes")
	envStore, err := envelope.NewStore(envDir, cfg.Envelopes.MaxEphemeralTTL, cfg.Envelopes.MaxDurableSize, migrationStarted)
	if err != nil {
		fatalError("envelope store open failed. Check node.data_dir", err)
	}
	rt.addCleanup(func() { _ = envStore.Close() })
	log.Printf("envelope store opened (max TTL=%ds, max durable=%d bytes)", cfg.Envelopes.MaxEphemeralTTL, cfg.Envelopes.MaxDurableSize)
	envStore.SetMaxDurableStoreMB(cfg.Envelopes.MaxDurableStoreMB)
	envStore.SetMaxFutureSkew(cfg.Envelopes.MaxFutureSkewSecs)
	envStore.SetMaxTopicBytes(cfg.Envelopes.MaxTopicBytes)
	// Topic rule pins: a one-time migration of today's effective rules, then
	// the operator's declared rule-setters (api.app_payments.topic_rule_signers).
	// Neither stops boot; a failure is logged and the next start retries.
	if _, err := envStore.MigrateTopicRulePins(time.Now()); err != nil {
		warnStartupError(slog.Default(), "topic rule migration failed", err)
	}
	if n, err := envStore.ApplyDeclaredTopicRules(cfg.API.AppPayments.TopicRuleSignerMap()); err != nil {
		warnStartupError(slog.Default(), "could not apply topic rule signers", err)
	} else if n > 0 {
		log.Printf("topic rule signers applied: %d", n)
	}

	sweepCtx, stopSweep := context.WithCancel(context.Background())
	sweepDone := make(chan struct{})
	go func() { // ephemeral envelope sweeper + durable capacity check
		defer close(sweepDone)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sweepCtx.Done():
				return
			case <-ticker.C:
			}
			if n := envStore.ExpireEphemeral(); n > 0 {
				logger.Info("expired ephemeral envelopes", "count", n)
			}
			if sizeB, full := envStore.CheckDurableCapacity(); full {
				logger.Warn("durable store full — rejecting new durable writes",
					"size_mb", sizeB/(1024*1024),
					"max_mb", cfg.Envelopes.MaxDurableStoreMB)
			}
		}
	}()
	// Cleanups run in reverse order, so the sweeper exits before the store closes.
	rt.addCleanup(func() { stopSweep(); <-sweepDone })

	// Point-to-point messaging (BRC-33)
	msgDir := filepath.Join(cfg.Node.DataDir, "messages")
	msgStore, err := anvilmsg.NewStore(msgDir, anvilmsg.Options{
		TTLSeconds:       cfg.Messaging.TTLSeconds,
		MaxPairMessages:  cfg.Messaging.MaxPairMessages,
		MaxPairBytes:     cfg.Messaging.MaxPairBytes,
		MaxInboxMessages: cfg.Messaging.MaxInboxMessages,
		MaxInboxBytes:    cfg.Messaging.MaxInboxBytes,
		MaxStoreMessages: cfg.Messaging.MaxStoreMessages,
		MaxStoreBytes:    cfg.Messaging.MaxStoreBytes,
		MigrationStarted: migrationStarted,
	})
	if err != nil {
		fatalError("message store open failed. Check node.data_dir", err)
	}
	rt.addCleanup(func() { _ = msgStore.Close() })
	log.Printf("message store opened (TTL %ds)", cfg.Messaging.TTLSeconds)

	// Periodic message expiry (demand decay added after gossipMgr init)
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			if n := msgStore.ExpireOld(); n > 0 {
				logger.Info("expired old messages", "count", n)
			}
		}
	}()

	mpool := setupMempool(cfg, logger)
	rt.addCleanup(mpool.Close)

	rt.proofStore = proofStore
	rt.mempool = mempool
	rt.arcClient = arcClient
	rt.broadcaster = broadcaster
	rt.envStore = envStore
	rt.msgStore = msgStore
	rt.mpool = mpool
}

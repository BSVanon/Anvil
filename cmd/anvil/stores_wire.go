package main

import (
	"log"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	anvilmsg "github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
)

func (rt *nodeRuntime) wireStores() {
	cfg, logger, migrationStarted := rt.cfg, rt.logger, rt.migrationStarted

	proofDir := filepath.Join(cfg.Node.DataDir, "proofs")
	proofStore, err := spv.NewProofStore(proofDir)
	if err != nil {
		log.Fatalf("proof store: %v", err)
	}
	rt.addCleanup(func() { _ = proofStore.Close() })

	mempool := txrelay.NewMempool()
	var arcClient *txrelay.ARCClient
	if cfg.ARC.Enabled {
		arcClient = txrelay.NewARCClientFromBroadcastersWithOptions(cfg.ARC.Broadcasters, txrelay.Options{RequestTimeout: cfg.Broadcast.RequestTimeoutDuration(), WalkTimeout: cfg.Broadcast.WalkTimeoutDuration(), Cooldown: cfg.Broadcast.CooldownDuration(), CooldownSet: true})
		log.Printf("broadcasters enabled: %s", arcClient.EndpointSummary())
		if cfg.ARC.TAALEnabled {
			log.Printf("deprecated ARC settings: taal_enabled, taal_url and taal_api_key will be removed; use [[arc.broadcasters]]")
		}
	}
	broadcaster := txrelay.NewBroadcaster(mempool, arcClient, logger)

	envDir := filepath.Join(cfg.Node.DataDir, "envelopes")
	envStore, err := envelope.NewStore(envDir, cfg.Envelopes.MaxEphemeralTTL, cfg.Envelopes.MaxDurableSize, migrationStarted)
	if err != nil {
		log.Fatalf("envelope store: %v", err)
	}
	rt.addCleanup(func() { _ = envStore.Close() })
	log.Printf("envelope store opened (max TTL=%ds, max durable=%d bytes)", cfg.Envelopes.MaxEphemeralTTL, cfg.Envelopes.MaxDurableSize)
	envStore.SetMaxDurableStoreMB(cfg.Envelopes.MaxDurableStoreMB)

	go func() { // ephemeral envelope sweeper + durable capacity check
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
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
		log.Fatalf("message store: %v", err)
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

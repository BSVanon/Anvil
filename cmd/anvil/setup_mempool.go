package main

import (
	"context"
	"log"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	mempoolpkg "github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/p2p"
	anvilstore "github.com/BSVanon/Anvil/internal/store"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/syndtr/goleveldb/leveldb"
)

// MempoolMeshAnnouncer is called to announce a P2P-observed tx to the mesh.
type MempoolMeshAnnouncer func(txid string, size int)

// mempoolComponents holds the mempool monitoring subsystem.
type mempoolComponents struct {
	index        *mempoolpkg.Index
	watcher      *mempoolpkg.Watcher
	monitor      *p2p.MempoolMonitor
	watchDB      *leveldb.DB
	cancel       context.CancelFunc
	meshAnnounce MempoolMeshAnnouncer
}

// setupMempool initialises the P2P mempool monitor, sharded index, and address
// watcher. Returns nil if mempool monitoring is disabled or no BSV nodes are
// configured.
func setupMempool(cfg *config.Config, logger *slog.Logger) *mempoolComponents {
	if !cfg.Mempool.Enabled || len(cfg.BSV.Nodes) == 0 {
		return nil
	}

	idx := mempoolpkg.NewIndex()

	// Open LevelDB for persistent watch hits
	watchDir := filepath.Join(cfg.Node.DataDir, "watch")
	watchDB, err := anvilstore.OpenWithRecover(watchDir, nil)
	if err != nil {
		log.Printf("watch store failed (non-fatal, in-memory only): %s", netguard.ErrorClass(err))
	}
	watcher := mempoolpkg.NewWatcher(watchDB, logger)

	// Build coverage map from config prefixes (or default to first 5 bytes)
	coverage := make(map[byte]struct{})
	if len(cfg.Mempool.Prefixes) > 0 {
		for _, p := range cfg.Mempool.Prefixes {
			if p >= 0 && p <= 255 {
				coverage[byte(p)] = struct{}{}
			}
		}
	} else {
		for i := byte(0); i < 5; i++ {
			coverage[i] = struct{}{}
		}
	}

	// mc is declared early so the onTx callback can reference meshAnnounce via closure
	mc := &mempoolComponents{index: idx, watcher: watcher, watchDB: watchDB}

	monitor := p2p.NewMempoolMonitor(
		cfg.BSV.Nodes[0], cfg.Chain().WireNet, coverage, cfg.Mempool.MaxTxSize,
		func(txHash chainhash.Hash, raw []byte) {
			var id [32]byte
			copy(id[:], txHash[:])
			idx.Add(id, mempoolpkg.TxMeta{
				FirstSeen: time.Now(),
				Size:      uint32(len(raw)), // #nosec G115 // len() non-negative, bounded by wire protocol
			})
			watcher.CheckTx(txHash, raw)
			// Announce to mesh peers (if wired)
			if mc.meshAnnounce != nil {
				mc.meshAnnounce(txHash.String(), len(raw))
			}
		},
		logger,
	)

	ctx, cancel := context.WithCancel(context.Background())
	// Auto-reconnect: if the BSV peer disconnects, retry every 30s.
	// Without this, a single peer disconnect kills mempool monitoring
	// for the lifetime of the node process.
	go monitor.StartWithReconnect(ctx, 30*time.Second)

	log.Printf("mempool monitor: connecting to the first configured BSV peer, coverage=%d prefixes (auto-reconnect)", len(coverage))

	// Periodic eviction
	ttl := time.Duration(cfg.Mempool.TTLSeconds) * time.Second
	if ttl == 0 {
		ttl = time.Hour
	}
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			cutoff := time.Now().Add(-ttl)
			if n := idx.ExpireBefore(cutoff); n > 0 {
				logger.Info("mempool evicted expired entries", "count", n)
			}
		}
	}()

	mc.monitor = monitor
	mc.cancel = cancel
	return mc
}

// Close shuts down the mempool monitor and closes the watch database.
func (mc *mempoolComponents) Close() {
	if mc == nil {
		return
	}
	if mc.cancel != nil {
		mc.cancel()
	}
	if mc.monitor != nil {
		mc.monitor.Stop()
	}
	if mc.watchDB != nil {
		_ = mc.watchDB.Close()
	}
}

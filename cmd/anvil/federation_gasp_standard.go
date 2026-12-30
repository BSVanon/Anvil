package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/util"
)

// defaultGASPSyncBackoffMaxSecs is overlay.gasp_sync_backoff_max_secs's
// default, used when a caller passes 0.
const defaultGASPSyncBackoffMaxSecs = 24 * 60 * 60

// newGASPSyncBackoff builds one loop's per-(peer, topic) backoff: the first
// window is one sync interval and the window is capped at backoffMaxSecs.
func newGASPSyncBackoff(intervalSecs, backoffMaxSecs int) *peerhygiene.SyncBackoff {
	if backoffMaxSecs <= 0 {
		backoffMaxSecs = defaultGASPSyncBackoffMaxSecs
	}
	return peerhygiene.NewSyncBackoff(time.Duration(intervalSecs)*time.Second, time.Duration(backoffMaxSecs)*time.Second)
}

// syncStandardPeersOnce is one standard-path GASP run. It walks the engine's
// SyncConfiguration as the pinned engine's StartGASPSync does (go-overlay-
// services v1.3.1, engine/engine.go:981-1013) and keeps its error contract: a
// cursor-read failure ends the run, a discovery failure is logged and returned
// at the end so the other topics still sync, and a peer's own failure is
// logged and the run goes on (syncWithPeer, :1117-1157, returns nil). Each
// (peer, topic) pull goes through syncCanonicalGASPPages, the page loop the
// named-peer fallback uses, behind the per-pair backoff, under the cursor key
// upstream uses (the peer URL).
func syncStandardPeersOnce(ctx context.Context, eng *engine.Engine, client util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker, backoff *peerhygiene.SyncBackoff) error {
	return syncStandardPeersRun(ctx, eng, client, logger, tracker, backoff, &gaspRunStats{})
}

func syncStandardPeersRun(ctx context.Context, eng *engine.Engine, client util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker, backoff *peerhygiene.SyncBackoff, stats *gaspRunStats) (runErr error) {
	var decisions gaspDecisionRuns
	defer func() { decisions.merge(stats, &runErr) }()
	pruneAnnouncedTopics(eng.SyncConfiguration)
	for topic, cfg := range eng.SyncConfiguration {
		if err := ctx.Err(); err != nil {
			return err
		}
		pull := func(ctx context.Context, stats *gaspRunStats) (error, bool) {
			return syncStandardTopic(ctx, eng, client, logger, tracker, backoff, stats, topic, cfg)
		}
		if decisions.start(ctx, eng, topic, logger, "StartGASPSync", pull) {
			continue
		}
		err, stop := pull(ctx, stats)
		if stop {
			return err
		}
		if runErr == nil {
			runErr = err
		}
	}
	return runErr
}

func syncStandardTopic(ctx context.Context, eng *engine.Engine, client util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker, backoff *peerhygiene.SyncBackoff, stats *gaspRunStats, topic string, cfg engine.SyncConfiguration) (error, bool) {
	if gaspAdmissionPaused(eng, topic) {
		stats.note(true, nil)
		return nil, false
	}
	if gate := gaspTopicQuotaGateFrom(ctx); gate != nil {
		skip, err := gate.skip(topic, logger)
		if err != nil {
			logger.Warn("GASP topic quota check failed", "topic", topic, "error_class", netguard.ErrorClass(err))
			return err, false
		}
		if skip {
			stats.noteQuotaSkip()
			return nil, false
		}
	}
	peers := cfg.Peers
	if cfg.Type == engine.SyncConfigurationSHIP {
		discovered, err := discoverSHIPSyncPeers(ctx, eng, topic)
		if err != nil {
			logger.Warn("GASP peer discovery failed", "topic", topic, "error_class", netguard.ErrorClass(err))
			return err, false
		}
		peers = discovered
	}
	logger.Info("GASP sync topic", "topic", topic, "peers", len(peers))
	completed := 0
	for _, peer := range peers {
		if gaspAdmissionPaused(eng, topic) {
			stats.note(true, nil)
			break
		}
		if err := ctx.Err(); err != nil {
			return err, true
		}
		lastInteraction, err := eng.Storage.GetLastInteraction(ctx, peer, topic)
		if err != nil {
			return err, true
		}
		skipped, pullErr := runBackedOffGASPPull(ctx, backoff, logger, peer, topic, func() (bool, error) {
			cursor, err := syncCanonicalGASPPages(ctx, eng, topic, peer, peer, peer, cfg.Concurrency, lastInteraction, client, logger, tracker)
			return cursor > lastInteraction, err
		})
		stats.note(skipped, pullErr)
		if !skipped && pullErr == nil {
			completed++
		}
	}
	if completed == len(peers) {
		tracker.RecordTopicSuccess(topic)
	}
	return nil, false
}

// runBackedOffGASPPull runs pull for one (peer, topic) pair unless the pair is
// in its backoff window, in which case nothing is sent and skipped is true.
// pull reports whether it moved the pair's cursor. A pull that moved the
// cursor, or ended cleanly (a short page with nothing new is healthy), clears
// the pair. Any other failure, including a full page whose cursor cannot move,
// starts or doubles the window and logs one warning; a pair is pulled at most
// once a window, so the warning cannot flood. A pull that ends while the run's
// context is done (shutdown, or the run's own deadline eaten by a slow pair
// ahead of this one) says nothing about the peer and is not recorded.
func runBackedOffGASPPull(ctx context.Context, backoff *peerhygiene.SyncBackoff, logger *slog.Logger, peer, topic string, pull func() (bool, error)) (skipped bool, err error) {
	if !backoff.Allow(peer, topic) {
		logger.Debug("GASP sync skipped; peer is backing off", append([]any{"topic", topic}, gaspLogPeerArgs(peer)...)...)
		return true, nil
	}
	progressed, err := pull()
	switch {
	case progressed || err == nil:
		if backoff.Clear(peer, topic) {
			logger.Info("GASP sync with peer recovered; backoff cleared", append([]any{"topic", topic}, gaspLogPeerArgs(peer)...)...)
		}
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
	default:
		if window, until, tracked := backoff.Fail(peer, topic); tracked {
			logger.Warn("GASP sync with peer made no progress; backing off", append([]any{"topic", topic,
				"window", window.String(), "until", until.UTC().Format(time.RFC3339), "error_class", netguard.ErrorClass(err)}, gaspLogPeerArgs(peer)...)...)
		} else {
			logBackoffTableFull(logger)
		}
	}
	return false, err
}

var backoffFullLog = struct {
	mu   sync.Mutex
	last time.Time
}{}

// resetBackoffTableFullLog lets the next table-full warning through. Tests use
// it so one test's warning does not hide another's.
func resetBackoffTableFullLog() {
	backoffFullLog.mu.Lock()
	backoffFullLog.last = time.Time{}
	backoffFullLog.mu.Unlock()
}

// logBackoffTableFull warns, at most once an hour, that the backoff table is
// full and a failing pair is being pulled at the normal cadence untracked.
func logBackoffTableFull(logger *slog.Logger) {
	backoffFullLog.mu.Lock()
	defer backoffFullLog.mu.Unlock()
	if !backoffFullLog.last.IsZero() && time.Since(backoffFullLog.last) < time.Hour {
		return
	}
	backoffFullLog.last = time.Now()
	logger.Warn("GASP sync backoff table is full; a failing peer is not being backed off")
}

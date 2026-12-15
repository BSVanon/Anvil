package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	goSdkOverlay "github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
)

// shipDiscoveryTimeout is the pinned engine's discovery lookup bound
// (engine/engine.go:1030).
const shipDiscoveryTimeout = 60 * time.Second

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

func syncStandardPeersRun(ctx context.Context, eng *engine.Engine, client util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker, backoff *peerhygiene.SyncBackoff, stats *gaspRunStats) error {
	var discoveryErr error
	for topic, cfg := range eng.SyncConfiguration {
		if err := ctx.Err(); err != nil {
			return err
		}
		if gate := gaspTopicQuotaGateFrom(ctx); gate != nil {
			skip, err := gate.skip(topic, logger)
			if err != nil {
				logger.Warn("GASP topic quota check failed", "topic", topic, "error", err)
				if discoveryErr == nil {
					discoveryErr = err
				}
				continue
			}
			if skip {
				stats.noteQuotaSkip()
				continue
			}
		}
		peers := cfg.Peers
		if cfg.Type == engine.SyncConfigurationSHIP {
			discovered, err := discoverSHIPSyncPeers(ctx, eng, topic)
			if err != nil {
				// One topic's discovery failing must not leave the others
				// unsynced (the map order is random); the run still reports it.
				logger.Warn("GASP peer discovery failed", "topic", topic, "error", err)
				if discoveryErr == nil {
					discoveryErr = err
				}
				continue
			}
			peers = discovered
		}
		logger.Info("GASP sync topic", "topic", topic, "peers", len(peers))
		for _, peer := range peers {
			if err := ctx.Err(); err != nil {
				return err
			}
			lastInteraction, err := eng.Storage.GetLastInteraction(ctx, peer, topic)
			if err != nil {
				return err
			}
			skipped, pullErr := runBackedOffGASPPull(ctx, backoff, logger, peer, topic, func() (bool, error) {
				cursor, err := syncCanonicalGASPPages(ctx, eng, topic, peer, peer, peer, cfg.Concurrency, lastInteraction, client, logger, tracker)
				return cursor > lastInteraction, err
			})
			stats.note(skipped, pullErr)
		}
	}
	return discoveryErr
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
		logger.Debug("GASP sync skipped; peer is backing off", "peer", peer, "topic", topic)
		return true, nil
	}
	progressed, err := pull()
	switch {
	case progressed || err == nil:
		if backoff.Clear(peer, topic) {
			logger.Info("GASP sync with peer recovered; backoff cleared", "peer", peer, "topic", topic)
		}
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
	default:
		if window, until, tracked := backoff.Fail(peer, topic); tracked {
			logger.Warn("GASP sync with peer made no progress; backing off", "peer", peer, "topic", topic,
				"window", window.String(), "until", until.UTC().Format(time.RFC3339), "error", err)
		} else {
			logBackoffTableFull(logger)
		}
	}
	return false, err
}

// discoverSHIPSyncPeers ports the pinned engine's discoverSHIPPeers and
// extractPeerEndpoints (engine/engine.go:1016-1114) unchanged, so a
// SHIP-type topic finds the same peers it did through StartGASPSync.
//
// Divergence from the canonical TypeScript engine (Engine.ts, around lines
// 1640-1660), which accepts a SHIP advertisement for every topic: the pinned
// Go engine maps only tm_ship and tm_slap, so any other SHIP-type topic finds
// no peers here, and no ls_ship query is made for it. This keeps the pinned
// behaviour.
func discoverSHIPSyncPeers(ctx context.Context, eng *engine.Engine, topic string) ([]string, error) {
	expected, known := shipDiscoveryProtocol(topic)
	if !known {
		return nil, nil
	}
	eng.LookupResolver.SetSLAPTrackers(eng.SLAPTrackers)
	query, err := json.Marshal(map[string]any{"topics": []string{topic}})
	if err != nil {
		return nil, err
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, shipDiscoveryTimeout)
	defer cancel()
	answer, err := eng.LookupResolver.Query(timeoutCtx, &lookup.LookupQuestion{Service: "ls_ship", Query: query})
	if err != nil {
		return nil, err
	}
	if answer == nil || answer.Type != lookup.AnswerTypeOutputList {
		return nil, nil
	}
	endpoints := make(map[string]struct{}, len(answer.Outputs))
	peers := make([]string, 0, len(answer.Outputs))
	for _, output := range answer.Outputs {
		domain := advertisedSyncDomain(eng, output, expected)
		if _, seen := endpoints[domain]; domain == "" || seen || domain == eng.HostingURL {
			continue
		}
		endpoints[domain] = struct{}{}
		peers = append(peers, domain)
	}
	return peers, nil
}

// shipDiscoveryProtocol is the pinned engine's expectedProtocolForTopic.
func shipDiscoveryProtocol(topic string) (goSdkOverlay.Protocol, bool) {
	switch topic {
	case "tm_ship":
		return goSdkOverlay.ProtocolSHIP, true
	case "tm_slap":
		return goSdkOverlay.ProtocolSLAP, true
	default:
		return "", false
	}
}

// advertisedSyncDomain is the pinned engine's parseAdvertisementDomain.
func advertisedSyncDomain(eng *engine.Engine, output *lookup.OutputListItem, expected goSdkOverlay.Protocol) string {
	if output == nil {
		return ""
	}
	beef, _, txid, err := transaction.ParseBeef(output.Beef)
	if err != nil || txid == nil {
		return ""
	}
	tx := beef.FindTransactionByHash(txid)
	if tx == nil || len(tx.Outputs) <= int(output.OutputIndex) {
		return ""
	}
	out := tx.Outputs[output.OutputIndex]
	if out == nil || out.LockingScript == nil || eng.Advertiser == nil {
		return ""
	}
	advertisement, err := eng.Advertiser.ParseAdvertisement(out.LockingScript)
	if err != nil || advertisement == nil || advertisement.Protocol != expected {
		return ""
	}
	return advertisement.Domain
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

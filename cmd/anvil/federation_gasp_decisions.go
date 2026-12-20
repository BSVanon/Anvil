package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"golang.org/x/sync/semaphore"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

type gaspDecisionGate interface {
	HasAdmissionFilter() bool
	AdmissionPaused() bool
}

func gaspAdmissionPaused(eng *engine.Engine, topic string) bool {
	manager, _ := eng.GetTopicManager(topic)
	gate, ok := manager.(gaspDecisionGate)
	return ok && gate.AdmissionPaused()
}

type gaspDecisionResult struct {
	stats gaspRunStats
	err   error
}

type gaspDecisionRuns []<-chan gaspDecisionResult

// A bound topic may wait for its filter. Keep that wait off the ordinary
// serial sync walk and off other bound topics' syncs.
func (runs *gaspDecisionRuns) start(ctx context.Context, eng *engine.Engine, topic string, logger *slog.Logger, site string, pull func(context.Context, *gaspRunStats) (error, bool)) bool {
	manager, _ := eng.GetTopicManager(topic)
	gate, ok := manager.(gaspDecisionGate)
	if !ok || !gate.HasAdmissionFilter() {
		return false
	}
	done := make(chan gaspDecisionResult, 1)
	*runs = append(*runs, done)
	go func() {
		var result gaspDecisionResult
		result.err = netguard.Contain(logger, site, func() error {
			err, _ := pull(withGASPRunStats(ctx, &result.stats), &result.stats)
			return err
		})
		done <- result
	}()
	return true
}

func (runs gaspDecisionRuns) merge(stats *gaspRunStats, runErr *error) {
	for _, done := range runs {
		result := <-done
		stats.completed += result.stats.completed
		stats.failed += result.stats.failed
		stats.backingOff += result.stats.backingOff
		stats.precheckRefused += result.stats.precheckRefused
		stats.quotaSkipped += result.stats.quotaSkipped
		if *runErr == nil {
			*runErr = result.err
		}
	}
}

// Two pages keep graph materialization bounded while allowing another topic
// to run when one page is waiting on a filter.
const boundGASPPageLimit = 2

var (
	boundGASPPages      = semaphore.NewWeighted(boundGASPPageLimit)
	errGASPPageCapacity = errors.New("waiting for bound GASP page capacity")
)

type gaspPageBudgetObserverKey struct{}

func syncAdmissionGASPPage(ctx context.Context, eng *engine.Engine, provider *gasp.GASP, cache *gaspNodeCacheRemote, concurrency int, logger *slog.Logger, logPrefix string, skips *gaspSkipRecord) error {
	manager, _ := eng.GetTopicManager(provider.Topic)
	var bound bool
	if snapshot, ok := manager.(interface {
		AdmissionSnapshot(context.Context) (context.Context, bool)
	}); ok {
		ctx, bound = snapshot.AdmissionSnapshot(ctx)
	} else if gate, ok := manager.(gaspDecisionGate); ok {
		bound = gate.HasAdmissionFilter()
	}
	if bound {
		if gaspAdmissionPaused(eng, provider.Topic) {
			return sidecar.ErrFilterUnavailable
		}
		if err := boundGASPPages.Acquire(ctx, 1); err != nil {
			return fmt.Errorf("%w: %w", errGASPPageCapacity, err)
		}
		defer boundGASPPages.Release(1)
		if observe, ok := ctx.Value(gaspPageBudgetObserverKey{}).(func(int64)); ok {
			observe(1)
			defer observe(-1)
		}
		if gaspAdmissionPaused(eng, provider.Topic) {
			return sidecar.ErrFilterUnavailable
		}
	}
	// Drop retained graph replies before giving another page the permit.
	defer cache.ResetRemembered()
	return syncGASPPage(ctx, provider, concurrency, logger, logPrefix, skips)
}

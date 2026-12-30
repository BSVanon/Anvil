package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"sync"

	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func gaspLogPeerArgs(endpoint string) []any {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil
	}
	switch parsed.Scheme {
	case "http", "https":
		return logaddr.Args("peer", parsed.Host)
	case "ws", "wss":
		if host := logaddr.URLHost(endpoint); host != "" {
			return []any{"peer", host}
		}
	}
	return nil
}

// The SDK prefix names the topic even when the endpoint yields no peer field.
func gaspPageLogging(logger *slog.Logger, topic, endpoint string) (*slog.Logger, string) {
	return logger.With(append([]any{"topic", topic}, gaspLogPeerArgs(endpoint)...)...), "[GASP Sync of " + topic + "]"
}

// syncGASPPage pulls one page the way the pinned gasp.Sync does (go-overlay-
// services v1.3.1, gasp/gasp.go:121-187, unidirectional), except for what one
// item's failure does. Upstream runs the page in an errgroup, so the first
// item that fails cancels the rest and the cursor never moves past it. The
// canonical TypeScript loop (ts-stack gasp-core src/GASP.ts:403-423) catches
// each item's error, warns, and carries on. This does the same: an item the
// node cannot admit (rejected, not topical, refused for quota, gone at the
// peer) is counted and the page completes. A failure that says nothing about
// the item (the run's context, a transport error, an HTTP 408, 429 or 5xx
// from the peer, a full declared-topic store, or a graph proving a block above
// the local header tip; gaspFailureFailsPage) still fails the page, so a peer
// that is down, or a node that is not ready, never moves the cursor past items
// it would have taken. Skipped items are recorded (gaspSkipRecord) and the
// first few of that page are named in one warning per page.
//
// It advances provider.LastInteraction over the served page exactly as
// upstream does; the caller decides whether to persist it.
func syncGASPPage(ctx context.Context, provider *gasp.GASP, concurrency int, logger *slog.Logger, skips *gaspSkipRecord) error {
	sources := pageFailureSources(provider)
	for _, source := range sources {
		_ = source.TakePeerFailure()
	}
	request := &gasp.InitialRequest{Version: provider.Version, Since: provider.LastInteraction, Limit: engine.DefaultGASPSyncLimit}
	response, err := provider.Remote.GetInitialResponse(ctx, request)
	if err != nil {
		return err
	}
	if response == nil || len(response.UTXOList) == 0 {
		return nil
	}
	outpoints := make([]*transaction.Outpoint, len(response.UTXOList))
	for i, utxo := range response.UTXOList {
		outpoints[i] = utxo.Outpoint()
	}
	held, err := provider.Storage.HasOutputs(ctx, outpoints)
	if err != nil {
		return err
	}
	if len(held) != len(outpoints) {
		return fmt.Errorf("GASP page: %d held answers for %d outputs", len(held), len(outpoints))
	}
	queued := make(map[transaction.Outpoint]struct{}, len(outpoints))
	queue := make([]*transaction.Outpoint, 0, len(outpoints))
	for i, utxo := range response.UTXOList {
		if utxo.Score > provider.LastInteraction {
			provider.LastInteraction = utxo.Score
		}
		if _, seen := queued[*outpoints[i]]; held[i] || seen {
			continue
		}
		queued[*outpoints[i]] = struct{}{}
		queue = append(queue, outpoints[i])
	}
	logger.Info("Processing GASP page", "count", len(queue), "since", request.Since)
	if skips == nil {
		skips = &gaspSkipRecord{}
	}
	skipMark := skips.mark()
	// One root at a time. The pinned storage keeps one temp store keyed by
	// outpoint, shared by every root, and DiscardGraph deletes by graph id: a
	// root that finishes would delete a shared parent another root still needs
	// (a missing-input error on its hydration). The concurrency argument is kept
	// for the callers' signatures; the page itself runs serially.
	failed, sample, err := processGASPPageItems(ctx, provider, queue, 1, logger, skips)
	if err != nil {
		return err
	}
	// A peer failure on a dependency now ends its item with that error, which
	// fails the page where it happened. A failure the storage or remote only
	// recorded (a node-state failure from the engine's own calls, or a peer
	// failure whose error was not passed up) holds the cursor here.
	for _, source := range sources {
		if held := source.TakePeerFailure(); held != nil {
			return fmt.Errorf("GASP page: a dependency failed and the item was skipped as unresolved: %w", held)
		}
	}
	if failed > 0 {
		attrs := []any{"failed", failed, "page", len(queue), "first_error", gaspPageErrorDetail(sample)}
		for i, skip := range skips.firstSince(skipMark, 3) {
			attrs = append(attrs, fmt.Sprintf("skipped_%d", i+1), skip.reason)
		}
		logger.Warn("GASP page items not admitted", attrs...)
	}
	return nil
}

// pageFailureSources returns the provider's remote and storage when they
// record failures the pinned engine swallows.
func pageFailureSources(provider *gasp.GASP) []gaspPageFailureSource {
	var sources []gaspPageFailureSource
	if source, ok := provider.Remote.(gaspPageFailureSource); ok {
		sources = append(sources, source)
	}
	if source, ok := provider.Storage.(gaspPageFailureSource); ok {
		sources = append(sources, source)
	}
	return sources
}

// processGASPPageItems runs each queued item to completion, at most
// concurrency at a time, each root with its own seen-node set (canon). It
// returns how many items failed on their own and the first such error, or
// pageErr when a failure ended the whole page.
func processGASPPageItems(ctx context.Context, provider *gasp.GASP, queue []*transaction.Outpoint, concurrency int, logger *slog.Logger, skips *gaspSkipRecord) (failed int, sample, pageErr error) {
	pageCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	limiter := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, outpoint := range queue {
		select {
		case limiter <- struct{}{}:
		case <-pageCtx.Done():
		}
		if pageCtx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer func() { <-limiter; wg.Done() }()
			err := netguard.Contain(logger, "GASPPageItem", func() error {
				return processGASPRoot(pageCtx, provider, outpoint)
			})
			if err == nil {
				return
			}
			if gaspFailureFailsPage(pageCtx, err) {
				cancel(err)
				return
			}
			skips.add(*outpoint, err)
			mu.Lock()
			failed++
			if sample == nil {
				sample = err
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if pageCtx.Err() != nil {
		return failed, sample, context.Cause(pageCtx)
	}
	return failed, sample, nil
}

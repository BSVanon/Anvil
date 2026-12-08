package main

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
)

// A caller that missed the cache just before another caller's whole fetch
// finished must find that node inside the flight, not fetch it again. The test
// holds the first caller in the gap between its miss and its fetch, lets a
// second caller fetch and store, then releases the first.
func TestGASPNodeCacheRechecksInsideTheFlightAfterAMiss(t *testing.T) {
	old := gaspNodeCacheAfterMiss
	t.Cleanup(func() { gaspNodeCacheAfterMiss = old })
	missed := make(chan struct{})
	release := make(chan struct{})
	var first atomic.Bool
	gaspNodeCacheAfterMiss = func() {
		if first.CompareAndSwap(false, true) {
			close(missed)
			<-release
		}
	}
	node, outpoint := stubNodeFor(t, 0)
	remote := &stubNodeRemote{node: node}
	cache := newGASPNodeCacheRemote(remote)
	graph := outpoint
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := cache.RequestNode(t.Context(), &graph, &outpoint, false); err != nil {
			t.Error(err)
		}
	}()
	<-missed
	if _, err := cache.RequestNode(t.Context(), &graph, &outpoint, false); err != nil {
		t.Fatal(err)
	}
	close(release)
	wg.Wait()
	if got := remote.calls.Load(); got != 1 {
		t.Fatalf("%d fetches, want 1: the caller that missed earlier fetched again", got)
	}
}

// The entry count stops caching too, whatever the bytes: with room for one
// entry, a second key is passed through.
func TestGASPNodeCacheEntryCap(t *testing.T) {
	old := gaspNodeCacheCap
	t.Cleanup(func() { gaspNodeCacheCap = old })
	gaspNodeCacheCap = 1
	node, outpoint := stubNodeFor(t, 0)
	remote := &stubNodeRemote{node: node}
	cache := newGASPNodeCacheRemote(remote)
	graph := outpoint
	ask := func(metadata bool) {
		if _, err := cache.RequestNode(t.Context(), &graph, &outpoint, metadata); err != nil {
			t.Fatal(err)
		}
	}
	ask(false)
	ask(false)
	if got := remote.calls.Load(); got != 1 {
		t.Fatalf("%d fetches for the first key, want 1", got)
	}
	ask(true)
	ask(true)
	if got := remote.calls.Load(); got != 3 {
		t.Fatalf("%d fetches with the cache full, want 3 (the second key is never cached)", got)
	}
}

// A node is counted with a fixed overhead for itself and for each input entry,
// so many small nodes are not counted as nearly free.
func TestGASPNodeSizeCountsOverhead(t *testing.T) {
	node, _ := stubNodeFor(t, 0)
	bare := gaspNodeSize(node)
	if bare < len(node.RawTx)+gaspNodeOverhead {
		t.Fatalf("size %d is under the transaction (%d) plus the node overhead (%d)", bare, len(node.RawTx), gaspNodeOverhead)
	}
	withInputs := *node
	withInputs.Inputs = map[string]*gasp.Input{"a": {Hash: "h"}, "b": nil}
	if got := gaspNodeSize(&withInputs); got < bare+2*gaspInputOverhead {
		t.Fatalf("two inputs added %d, want at least %d", got-bare, 2*gaspInputOverhead)
	}
}

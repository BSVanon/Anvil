package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// stubNodeRemote serves one outpoint and counts the requests.
type stubNodeRemote struct {
	gasp.Remote
	node  *gasp.Node
	calls atomic.Int32
	delay time.Duration
	err   error
}

func (r *stubNodeRemote) RequestNode(_ context.Context, graphID, _ *transaction.Outpoint, _ bool) (*gasp.Node, error) {
	r.calls.Add(1)
	time.Sleep(r.delay)
	if r.err != nil {
		return nil, r.err
	}
	node := *r.node
	node.GraphID = graphID
	return &node, nil
}

func stubNodeFor(t *testing.T, padding int) (*gasp.Node, transaction.Outpoint) {
	t.Helper()
	f := newTravFixture(t, 1)
	node := *f.remote.nodes[f.parent]
	node.TxMetadata = strings.Repeat("m", padding)
	return &node, f.parent
}

// Callers that miss the cache just before another caller's fetch finishes
// must not start a second fetch.
func TestGASPNodeCacheSharesOneFetchAmongConcurrentCallers(t *testing.T) {
	node, outpoint := stubNodeFor(t, 0)
	remote := &stubNodeRemote{node: node, delay: 2 * time.Millisecond}
	cache := newGASPNodeCacheRemote(remote)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(time.Duration(i%4) * time.Millisecond)
			graph := transaction.Outpoint{Index: uint32(i)}
			got, err := cache.RequestNode(t.Context(), &graph, &outpoint, false)
			if err != nil || got == nil || *got.GraphID != graph {
				t.Errorf("caller %d: node %v err %v, want the node under its own graph id", i, got, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := remote.calls.Load(); got != 1 {
		t.Fatalf("%d fetches for one outpoint, want 1", got)
	}
}

func TestGASPNodeCacheNeverCachesAnError(t *testing.T) {
	node, outpoint := stubNodeFor(t, 0)
	remote := &stubNodeRemote{node: node, err: errors.New("down")}
	cache := newGASPNodeCacheRemote(remote)
	graph := outpoint
	for i := 0; i < 3; i++ {
		if _, err := cache.RequestNode(t.Context(), &graph, &outpoint, false); err == nil {
			t.Fatal("an error was swallowed")
		}
	}
	if got := remote.calls.Load(); got != 3 {
		t.Fatalf("%d fetches for 3 failing requests, want each asked again", got)
	}
}

func TestGASPNodeCacheByteLimits(t *testing.T) {
	oldTotal, oldNode := gaspNodeCacheBytes, gaspNodeCacheNodeBytes
	t.Cleanup(func() { gaspNodeCacheBytes, gaspNodeCacheNodeBytes = oldTotal, oldNode })
	node, outpoint := stubNodeFor(t, 0)
	size := gaspNodeSize(node)
	graph := outpoint
	fetches := func(cache *gaspNodeCacheRemote, remote *stubNodeRemote, times int) int32 {
		for i := 0; i < times; i++ {
			if _, err := cache.RequestNode(t.Context(), &graph, &outpoint, false); err != nil {
				t.Fatal(err)
			}
		}
		return remote.calls.Load()
	}

	t.Run("a node over the per-node limit is passed through", func(t *testing.T) {
		gaspNodeCacheBytes, gaspNodeCacheNodeBytes = 1<<30, size-1
		remote := &stubNodeRemote{node: node}
		if got := fetches(newGASPNodeCacheRemote(remote), remote, 3); got != 3 {
			t.Fatalf("%d fetches, want 3 (never cached)", got)
		}
	})
	t.Run("a node within both limits is cached", func(t *testing.T) {
		gaspNodeCacheBytes, gaspNodeCacheNodeBytes = size, size
		remote := &stubNodeRemote{node: node}
		if got := fetches(newGASPNodeCacheRemote(remote), remote, 3); got != 1 {
			t.Fatalf("%d fetches, want 1", got)
		}
	})
	t.Run("the byte budget stops caching once it is spent", func(t *testing.T) {
		gaspNodeCacheBytes, gaspNodeCacheNodeBytes = size, size
		remote := &stubNodeRemote{node: node}
		cache := newGASPNodeCacheRemote(remote)
		// Metadata off and on are two keys for the same node; the budget holds one.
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
			t.Fatalf("%d fetches after the budget was spent, want 3 (the second key is never cached)", got)
		}
		cache.ResetRemembered()
		ask(true)
		ask(true)
		if got := remote.calls.Load(); got != 4 {
			t.Fatalf("%d fetches after a reset, want 4 (the budget is free again)", got)
		}
	})
}

// A reply that is a different transaction from the one asked for is refused
// and not cached.
func TestGASPNodeCacheRefusesAMismatchedReply(t *testing.T) {
	node, outpoint := stubNodeFor(t, 0)
	remote := &stubNodeRemote{node: node}
	cache := newGASPNodeCacheRemote(remote)
	wrong := transaction.Outpoint{Txid: outpoint.Txid, Index: outpoint.Index + 1}
	graph := outpoint
	for i := 0; i < 2; i++ {
		_, err := cache.RequestNode(t.Context(), &graph, &wrong, false)
		if !errors.Is(err, errGASPNodeMismatch) {
			t.Fatalf("err = %v, want a mismatch", err)
		}
	}
	if got := remote.calls.Load(); got != 2 {
		t.Fatalf("%d fetches, want 2 (a mismatched reply is never cached)", got)
	}
}

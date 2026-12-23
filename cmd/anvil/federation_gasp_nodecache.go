package main

import (
	"context"
	"sync"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"golang.org/x/sync/singleflight"
)

// The cache holds at most gaspNodeCacheCap replies and gaspNodeCacheBytes of
// them, and never one over gaspNodeCacheNodeBytes. A reply is one guarded HTTP
// body, which can be tens of MB, so the entry count alone bounds nothing: the
// byte budget does. Over a limit a reply is passed through uncached.
//
// A node larger than a root's byte budget (overlay.gasp_max_graph_bytes, at
// most 64 MiB) is refused by the walk anyway, so the per-node limit is that
// ceiling: a node the walk accepts is cached and fetched once, and a shared
// ancestor is not fetched again by each dependent. The total holds one such
// graph.
var (
	gaspNodeCacheCap       = 4096
	gaspNodeCacheBytes     = 64 << 20
	gaspNodeCacheNodeBytes = 64 << 20
)

// gaspNodeOverhead and gaspInputOverhead are what a cached node holds beyond
// its strings: the Node struct, its pointers, and the map entry and pointer
// for each input. They are estimates, set high so a cache of many small nodes
// is not counted as empty.
const (
	gaspNodeOverhead  = 256
	gaspInputOverhead = 96
)

// gaspNodeCacheAfterMiss runs between a caller's cache miss and its fetch. It
// is a no-op; a test blocks in it to make another caller's whole fetch land in
// that gap, which is what the re-check inside the flight is for.
var gaspNodeCacheAfterMiss = func() {}

type gaspNodeKey struct {
	outpoint transaction.Outpoint
	metadata bool
}

// gaspNodeCacheRemote keeps the successful node replies of one page so an
// ancestor shared by several roots (a funding parent that many adverts spend)
// is fetched from the peer once, not once per root. The canonical TypeScript
// GASP fetches it every time; this is load reduction, not canon. It is cleared
// per page (ResetRemembered, where the page loops advance), not per pass, so
// its memory is bounded by one page.
//
// It is safe because a node is content-addressed by its transaction and the
// output index, and a reply is cached only after it succeeded and proved to be
// the transaction and output asked for: an error (a 410, a 5xx, a transport
// failure, a refused reply) is never cached, so every later request asks the
// peer again and classifies its own error. What a caller gets back is a copy of
// the node with GraphID set to the graph id it asked under. Concurrent requests
// for one outpoint share one fetch, and a fetch that finds the node already
// cached uses it.
type gaspNodeCacheRemote struct {
	gasp.Remote

	mu     sync.Mutex
	nodes  map[gaspNodeKey]*gasp.Node
	bytes  int
	flight singleflight.Group
}

func newGASPNodeCacheRemote(remote gasp.Remote) *gaspNodeCacheRemote {
	return &gaspNodeCacheRemote{Remote: remote, nodes: make(map[gaspNodeKey]*gasp.Node)}
}

func (c *gaspNodeCacheRemote) lookup(key gaspNodeKey) (*gasp.Node, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	node, ok := c.nodes[key]
	return node, ok
}

func (c *gaspNodeCacheRemote) RequestNode(ctx context.Context, graphID, outpoint *transaction.Outpoint, metadata bool) (*gasp.Node, error) {
	if outpoint == nil || graphID == nil {
		return c.Remote.RequestNode(ctx, graphID, outpoint, metadata)
	}
	key := gaspNodeKey{outpoint: *outpoint, metadata: metadata}
	node, ok := c.lookup(key)
	if !ok {
		gaspNodeCacheAfterMiss()
		// The fetch is asked under the first requester's graph id, and the node
		// is re-labelled for each caller below. The cache is checked again
		// inside the flight: a caller that missed before another's flight
		// finished must not start a second fetch.
		value, err, _ := c.flight.Do(flightName(key), func() (any, error) {
			if held, ok := c.lookup(key); ok {
				return held, nil
			}
			fetchCtx, tally := withGASPReplyTally(ctx)
			fetched, err := c.Remote.RequestNode(fetchCtx, graphID, outpoint, metadata)
			// A reply from the peer counts toward the run's byte limit (one
			// fetch, however many callers share it), whether it is kept or not:
			// the bytes of a refused, undecodable or mismatched reply were
			// downloaded too. The bytes read are counted when the client counts
			// them; a remote that reads no HTTP body counts the node's size.
			read := tally.Load()
			if read == 0 && fetched != nil {
				read = int64(gaspNodeSize(fetched))
			}
			gaspRunBytesFrom(ctx).add(int(read))
			if err != nil || fetched == nil {
				return fetched, err
			}
			if err := checkGASPNodeOutpoint(fetched, outpoint); err != nil {
				return nil, err
			}
			c.store(key, fetched)
			return fetched, nil
		})
		if err != nil {
			return nil, err
		}
		node, _ = value.(*gasp.Node)
		if node == nil {
			return nil, nil
		}
	}
	labelled := *node
	root := *graphID
	labelled.GraphID = &root
	return &labelled, nil
}

// store keeps a reply that fits the limits.
func (c *gaspNodeCacheRemote) store(key gaspNodeKey, node *gasp.Node) {
	size := gaspNodeSize(node)
	c.mu.Lock()
	defer c.mu.Unlock()
	if size > gaspNodeCacheNodeBytes || c.bytes+size > gaspNodeCacheBytes || len(c.nodes) >= gaspNodeCacheCap {
		return
	}
	c.nodes[key] = node
	c.bytes += size
}

// gaspNodeSize is the bytes a node holds: its transaction, proof and metadata,
// and a fixed overhead for the node and for each input entry.
func gaspNodeSize(node *gasp.Node) int {
	size := gaspNodeOverhead + len(node.RawTx) + len(node.TxMetadata) + len(node.OutputMetadata)
	if node.Proof != nil {
		size += len(*node.Proof)
	}
	for key, input := range node.Inputs {
		size += gaspInputOverhead + len(key)
		if input != nil {
			size += len(input.Hash)
		}
	}
	return size
}

func flightName(key gaspNodeKey) string {
	if key.metadata {
		return key.outpoint.String() + "/m"
	}
	return key.outpoint.String()
}

// ResetRemembered drops the cache between pages.
func (c *gaspNodeCacheRemote) ResetRemembered() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.nodes)
	c.bytes = 0
}

// TakePeerFailure forwards the wrapped remote's held page failure, if it keeps
// one, so the page loop still sees it through this wrapper.
func (c *gaspNodeCacheRemote) TakePeerFailure() error {
	if source, ok := c.Remote.(gaspPageFailureSource); ok {
		return source.TakePeerFailure()
	}
	return nil
}

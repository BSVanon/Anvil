package main

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
)

// gaspGraphLimits bounds the dependency graph one GASP root may build: how many
// transactions it may hold, and how many node bytes it may fetch. They are
// overlay.gasp_max_graph_nodes and overlay.gasp_max_graph_bytes. The same bytes
// bound what the storage may rebuild for the graph (v3engine.
// WithGASPGraphRebuildBytes). A root over either is refused and skipped; the
// cursor moves past it.
type gaspGraphLimits struct {
	nodes int
	bytes int
}

// Defaults of the two config keys, used when a context carries none.
var defaultGASPGraphLimits = gaspGraphLimits{nodes: 256, bytes: 32 << 20}

type gaspGraphLimitsKey struct{}

// withGASPGraphLimits carries the configured limits to the page loops, which
// are reached from the sync loops without a config of their own.
func withGASPGraphLimits(ctx context.Context, limits gaspGraphLimits) context.Context {
	return context.WithValue(ctx, gaspGraphLimitsKey{}, limits)
}

func gaspGraphLimitsFrom(ctx context.Context) gaspGraphLimits {
	limits, _ := ctx.Value(gaspGraphLimitsKey{}).(gaspGraphLimits)
	if limits.nodes <= 0 {
		limits.nodes = defaultGASPGraphLimits.nodes
	}
	if limits.bytes <= 0 {
		limits.bytes = defaultGASPGraphLimits.bytes
	}
	return limits
}

// errGASPGraphTooLarge marks a root whose graph is over a limit. It is a
// refusal of the item, not a failure of the peer or of this node: the item is
// skipped and the cursor advances (isGASPItemRefusal). Fetches cancelled
// because of it are not counted as peer failures either (the remote layer
// ignores an error whose context is done).
var errGASPGraphTooLarge = errors.New("GASP graph is over the per-root limit")

// gaspRootBudget counts one root's graph against the limits. The nodes are
// counted when processed (serially), the bytes as the replies arrive (a root's
// dependencies are fetched a few at a time).
type gaspRootBudget struct {
	limits gaspGraphLimits
	nodes  int
	bytes  atomic.Int64
}

func (b *gaspRootBudget) addNode() error {
	b.nodes++
	if b.nodes > b.limits.nodes {
		return errGASPGraphTooLarge
	}
	return nil
}

func (b *gaspRootBudget) addBytes(node *gasp.Node) error {
	if b.bytes.Add(int64(gaspNodeSize(node))) > int64(b.limits.bytes) {
		return errGASPGraphTooLarge
	}
	return nil
}

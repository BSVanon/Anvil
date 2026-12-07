package main

import (
	"context"
	"net/http"
	"sync"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// rootGraphCap bounds the outpoint-to-root map of one page of one pull: a page
// is at most engine.DefaultGASPSyncLimit roots, so 65536 outpoints is room for
// dozens of dependencies under each. At about 100 bytes an entry that is under
// 7 MB. Past the cap an outpoint is simply not recorded, and a request under it
// keeps the pinned engine's parent graph id (the earlier behaviour).
const rootGraphCap = 1 << 16

// rootGraphRemote makes the dependency requests of the pinned GASP carry the
// canonical graph id. The pinned engine asks for a dependency with graphID set
// to the immediate parent (go-overlay-services v1.3.1, gasp/gasp.go:366 and
// :456), while the canonical TypeScript GASP asks with the root graph id
// (GASP.ts:602, node.graphID). A server finds a node inside the BEEF of the
// output named by the graph id (Anvil's server: handlers_gasp.go
// ProvideForeignGASPNode -> engine.go:1259 FindOutput(graphID), :1291 the
// transaction is found in that output's BEEF), so a parent that is itself
// unmined and not held as an output answers 404 and no unmined graph deeper
// than one level could be served. This wrapper records, for every node it
// returns, which root the node belongs to, and asks for a dependency under its
// root. A server that answers the root form with 404 (a peer that resolves only
// the parent form) is asked once more with the parent form. The map lives for
// one page of one pull; ResetRemembered clears it.
type rootGraphRemote struct {
	gasp.Remote

	mu    sync.Mutex
	roots map[transaction.Outpoint]transaction.Outpoint
}

func newRootGraphRemote(remote gasp.Remote) *rootGraphRemote {
	return &rootGraphRemote{Remote: remote, roots: make(map[transaction.Outpoint]transaction.Outpoint)}
}

func (r *rootGraphRemote) RequestNode(ctx context.Context, graphID, outpoint *transaction.Outpoint, metadata bool) (*gasp.Node, error) {
	if outpoint == nil {
		return r.Remote.RequestNode(ctx, graphID, outpoint, metadata)
	}
	if graphID == nil || *graphID == *outpoint {
		node, err := r.Remote.RequestNode(ctx, graphID, outpoint, metadata)
		if err == nil {
			r.remember(*outpoint, *outpoint)
		}
		return node, err
	}
	root, known := r.rootOf(*graphID)
	if !known || root == *graphID {
		node, err := r.Remote.RequestNode(ctx, graphID, outpoint, metadata)
		if err == nil && known {
			r.remember(*outpoint, root)
		}
		return node, err
	}
	rootID := root
	node, err := r.Remote.RequestNode(ctx, &rootID, outpoint, metadata)
	if err != nil && gaspHTTPStatus(err) == http.StatusNotFound {
		node, err = r.Remote.RequestNode(ctx, graphID, outpoint, metadata)
	}
	if err == nil {
		r.remember(*outpoint, root)
	}
	return node, err
}

func (r *rootGraphRemote) rootOf(outpoint transaction.Outpoint) (transaction.Outpoint, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	root, ok := r.roots[outpoint]
	return root, ok
}

func (r *rootGraphRemote) remember(outpoint, root transaction.Outpoint) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.roots[outpoint]; !ok && len(r.roots) >= rootGraphCap {
		return
	}
	r.roots[outpoint] = root
}

// ResetRemembered drops the map between pages.
func (r *rootGraphRemote) ResetRemembered() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.roots)
}

// TakePeerFailure forwards the wrapped remote's held page failure, if it keeps
// one, so the page loop still sees it through this wrapper.
func (r *rootGraphRemote) TakePeerFailure() error {
	if source, ok := r.Remote.(gaspPageFailureSource); ok {
		return source.TakePeerFailure()
	}
	return nil
}

package main

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type permanentlyUnavailableError struct {
	graphID    transaction.Outpoint
	err        error
	remembered bool
}

func (e *permanentlyUnavailableError) Error() string {
	return fmt.Sprintf("GASP graph %s is permanently unavailable: %v", e.graphID.String(), e.err)
}

func (e *permanentlyUnavailableError) Unwrap() error { return e.err }

type unavailableSkippingRemote struct {
	gasp.Remote
	peer    string
	topic   string
	tracker *gaspstatus.Tracker

	mu      sync.Mutex
	skipped map[transaction.Outpoint]struct{}
	pageMax float64
	pageLen int

	failures peerFailureRecorder
	// holdRootNotFound makes a 404 for a root's own node request a page failure
	// (the member route, whose presence was probed); a dependency's 404 never is.
	holdRootNotFound bool
}

const unavailableRememberCap = int(engine.DefaultGASPSyncLimit)

func newUnavailableSkippingRemote(remote gasp.Remote, peer, topic string, tracker *gaspstatus.Tracker) *unavailableSkippingRemote {
	return &unavailableSkippingRemote{
		Remote: remote, peer: peer, topic: topic, tracker: tracker,
		skipped:  make(map[transaction.Outpoint]struct{}),
		failures: peerFailureRecorder{matches: gaspPeerFailure},
	}
}

func (r *unavailableSkippingRemote) GetInitialResponse(ctx context.Context, request *gasp.InitialRequest) (*gasp.InitialResponse, error) {
	response, err := r.Remote.GetInitialResponse(ctx, request)
	if err != nil || response == nil {
		return response, err
	}
	pageMax := request.Since
	for _, output := range response.UTXOList {
		if output.Score > pageMax {
			pageMax = output.Score
		}
	}
	r.mu.Lock()
	r.pageMax, r.pageLen = pageMax, len(response.UTXOList)
	r.mu.Unlock()
	filtered := make([]*gasp.Output, 0, len(response.UTXOList))
	for _, output := range response.UTXOList {
		outpoint := *output.Outpoint()
		r.mu.Lock()
		_, local := r.skipped[outpoint]
		r.mu.Unlock()
		if local || r.tracker.HasUnavailableSkip(r.peer, r.topic, outpoint.String()) {
			continue
		}
		filtered = append(filtered, output)
	}
	copyResponse := *response
	copyResponse.UTXOList = filtered
	return &copyResponse, nil
}

func (r *unavailableSkippingRemote) Page() (float64, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pageMax, r.pageLen
}

func (r *unavailableSkippingRemote) RequestNode(ctx context.Context, graphID, outpoint *transaction.Outpoint, metadata bool) (*gasp.Node, error) {
	node, err := r.Remote.RequestNode(ctx, graphID, outpoint, metadata)
	if err == nil || gaspHTTPStatus(err) != v3engine.GASPNodePermanentlyUnavailableStatus {
		// A fetch this node cancelled (a sibling over the per-root budget, or
		// the run ending) is not the peer's failure; the run ending still
		// fails the page through gaspFailureFailsPage.
		if err != nil && ctx.Err() != nil {
			return node, err
		}
		if r.holdRootNotFound && gaspHTTPStatus(err) == http.StatusNotFound && outpoint != nil && (graphID == nil || *graphID == *outpoint) {
			r.failures.noteAlways(err)
		} else {
			r.failures.note(err)
		}
		return node, err
	}
	root := outpoint
	if graphID != nil {
		root = graphID
	}
	if root == nil {
		return nil, err
	}
	r.mu.Lock()
	_, remembered := r.skipped[*root]
	if !remembered && len(r.skipped) < unavailableRememberCap {
		r.skipped[*root] = struct{}{}
		remembered = true
	}
	r.mu.Unlock()
	r.tracker.RecordUnavailableSkip(r.peer, r.topic, root.String())
	return nil, &permanentlyUnavailableError{graphID: *root, err: err, remembered: remembered}
}

// TakePeerFailure returns the first dependency fetch failure that was the
// peer's (transport, 408, 429, 5xx) since the last call, and clears it.
func (r *unavailableSkippingRemote) TakePeerFailure() error { return r.failures.take() }

func (r *unavailableSkippingRemote) ResetRemembered() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.skipped)
}

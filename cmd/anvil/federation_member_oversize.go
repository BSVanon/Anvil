package main

import (
	"context"
	"fmt"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type memberGASPOversizeError struct {
	graphID    transaction.Outpoint
	err        error
	remembered bool
}

func (e *memberGASPOversizeError) Error() string {
	return fmt.Sprintf("member GASP graph %s exceeds the serve limit: %v", e.graphID.String(), e.err)
}

func (e *memberGASPOversizeError) Unwrap() error { return e.err }

type oversizeSkippingRemote struct {
	gasp.Remote
	peer    string
	topic   string
	tracker *gaspstatus.Tracker

	mu      sync.Mutex
	skipped map[transaction.Outpoint]struct{}
}

const memberOversizeRememberCap = int(engine.DefaultGASPSyncLimit)

func newOversizeSkippingRemote(remote gasp.Remote, peer, topic string, tracker *gaspstatus.Tracker) *oversizeSkippingRemote {
	return &oversizeSkippingRemote{
		Remote: remote, peer: peer, topic: topic, tracker: tracker,
		skipped: make(map[transaction.Outpoint]struct{}),
	}
}

func (r *oversizeSkippingRemote) GetInitialResponse(ctx context.Context, request *gasp.InitialRequest) (*gasp.InitialResponse, error) {
	response, err := r.Remote.GetInitialResponse(ctx, request)
	if err != nil || response == nil {
		return response, err
	}
	filtered := make([]*gasp.Output, 0, len(response.UTXOList))
	for _, output := range response.UTXOList {
		outpoint := *output.Outpoint()
		r.mu.Lock()
		_, local := r.skipped[outpoint]
		r.mu.Unlock()
		if local || r.tracker.HasOversizeSkip(r.peer, r.topic, outpoint.String()) {
			continue
		}
		filtered = append(filtered, output)
	}
	copyResponse := *response
	copyResponse.UTXOList = filtered
	return &copyResponse, nil
}

func (r *oversizeSkippingRemote) RequestNode(ctx context.Context, graphID, outpoint *transaction.Outpoint, metadata bool) (*gasp.Node, error) {
	node, err := r.Remote.RequestNode(ctx, graphID, outpoint, metadata)
	if err == nil || gaspHTTPStatus(err) != v3engine.MemberGASPNodeTooLargeStatus {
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
	if !remembered && len(r.skipped) < memberOversizeRememberCap {
		r.skipped[*root] = struct{}{}
		remembered = true
	}
	r.mu.Unlock()
	r.tracker.RecordOversizeSkip(r.peer, r.topic, root.String())
	return nil, &memberGASPOversizeError{graphID: *root, err: err, remembered: remembered}
}

func (r *oversizeSkippingRemote) ResetRemembered() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.skipped)
}

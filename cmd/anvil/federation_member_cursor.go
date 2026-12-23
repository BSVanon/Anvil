package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
)

var errMemberGASPFallbackStalled = errors.New("canonical GASP sync stalled on a full equal-score page")

type memberSyncCursor struct {
	Score float64
	After *transaction.Outpoint
}

func (c memberSyncCursor) equal(other memberSyncCursor) bool {
	if c.Score != other.Score || (c.After == nil) != (other.After == nil) {
		return false
	}
	return c.After == nil || c.After.Equal(other.After)
}

type memberSyncCursorStorage interface {
	GetMemberSyncCursor(context.Context, string, string) (float64, *transaction.Outpoint, error)
	UpdateMemberSyncCursor(context.Context, string, string, float64, *transaction.Outpoint) error
}

type memberSyncWireRequest struct {
	Version int                   `json:"version"`
	Since   float64               `json:"since"`
	Limit   uint32                `json:"limit,omitempty"`
	After   *transaction.Outpoint `json:"after,omitempty"`
}

type memberSyncWireResponse struct {
	UTXOList []*gasp.Output        `json:"UTXOList"`
	Since    float64               `json:"since"`
	After    *transaction.Outpoint `json:"after,omitempty"`
	// Resume is set when the serving node's bounded scan ended the page: the
	// position past the outputs listed, so the cursor moves over a long run of
	// spent entries.
	Resume *memberSyncWireResume `json:"resume,omitempty"`
}

type memberSyncWireResume struct {
	Since float64              `json:"since"`
	After transaction.Outpoint `json:"after"`
}

type memberCursorRemote struct {
	gasp.Remote
	endpoint, topic string
	client          util.HTTPClient
	limiter         *gaspPeerRequestLimiter

	mu          sync.Mutex
	cursor      memberSyncCursor
	pageCursor  memberSyncCursor
	pageSize    int
	pageHasNext bool
}

func (r *memberCursorRemote) GetInitialResponse(ctx context.Context, request *gasp.InitialRequest) (*gasp.InitialResponse, error) {
	if err := r.limiter.wait(ctx, r.endpoint); err != nil {
		return nil, err
	}
	r.mu.Lock()
	cursor := r.cursor
	r.mu.Unlock()
	body, err := json.Marshal(memberSyncWireRequest{Version: request.Version, Since: request.Since, Limit: request.Limit, After: cursor.After})
	if err != nil {
		return nil, err
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint+"/requestSyncResponse", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("X-BSV-Topic", r.topic)
	response, err := r.client.Do(httpRequest)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		raw, readErr := io.ReadAll(response.Body)
		if readErr != nil {
			return nil, &util.HTTPError{StatusCode: response.StatusCode, Err: readErr}
		}
		return nil, &util.HTTPError{StatusCode: response.StatusCode, Err: fmt.Errorf("server error: %s", string(raw))}
	}
	var wire memberSyncWireResponse
	if err := json.NewDecoder(response.Body).Decode(&wire); err != nil {
		return nil, err
	}
	pageCursor := cursor
	if len(wire.UTXOList) > 0 {
		last := wire.UTXOList[len(wire.UTXOList)-1]
		if wire.After == nil || wire.Since != last.Score || !wire.After.Equal(last.Outpoint()) {
			return nil, errors.New("member sync response has invalid page cursor")
		}
		pageCursor = memberSyncCursor{Score: wire.Since, After: wire.After}
	}
	hasNext := len(wire.UTXOList) > 0
	if wire.Resume != nil {
		after := wire.Resume.After
		pageCursor = memberSyncCursor{Score: wire.Resume.Since, After: &after}
		hasNext = true
	}
	r.mu.Lock()
	r.pageCursor, r.pageSize, r.pageHasNext = pageCursor, len(wire.UTXOList), hasNext
	r.mu.Unlock()
	return &gasp.InitialResponse{UTXOList: wire.UTXOList, Since: wire.Since}, nil
}

func (r *memberCursorRemote) Page() (memberSyncCursor, int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pageCursor, r.pageSize, r.pageHasNext
}

func (r *memberCursorRemote) Commit(cursor memberSyncCursor) {
	r.mu.Lock()
	r.cursor = cursor
	r.mu.Unlock()
}

func syncMemberGASPPages(ctx context.Context, eng *engine.Engine, topic, peer, endpoint string, concurrency int, cursor memberSyncCursor, client util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker, cursors memberSyncCursorStorage) (memberSyncCursor, error) {
	logPrefix := "[GASP Sync of " + topic + " with " + peer + "]"
	ctx = withGASPDependency4xxMemo(ctx)
	ctx = withGASPDependencyPeer(ctx, gaspRemoteHost(endpoint))
	if tracker == nil {
		tracker = gaspstatus.New(0)
	}
	limiter := gaspPeerRequestLimiterFrom(ctx)
	base := newGASPPeerRateRemote(engine.NewOverlayGASPRemote(endpoint, topic, gaspReplyCountingClient{base: client}, 8), endpoint, limiter)
	cursorRemote := &memberCursorRemote{Remote: base, endpoint: endpoint, topic: topic, client: client, limiter: limiter, cursor: cursor}
	oversizeSkipping := newOversizeSkippingRemote(cursorRemote, peer, topic, tracker)
	unavailableSkipping := newUnavailableSkippingRemote(oversizeSkipping, peer, topic, tracker)
	// The route-presence probe already found the member route, so a 404 for a
	// root's own node request means the route went away mid-run: hold the
	// cursor. A 404 for a dependency only says that graph is not served.
	unavailableSkipping.holdRootNotFound = true
	nodeCache := newGASPNodeCacheRemote(unavailableSkipping)
	provider := gasp.NewGASP(gasp.Params{Storage: newNodeStateGASPStorage(v3engine.NewGASPStorage(topic, eng, nil, v3engine.WithGASPGraphRebuildBytes(gaspGraphLimitsFrom(ctx).bytes))), Remote: nodeCache,
		LastInteraction: cursor.Score, LogPrefix: &logPrefix, Unidirectional: true, Concurrency: concurrency, Topic: topic})
	ctx = withGASPRootPrecheck(ctx, newGASPRootPrecheck(eng, topic))
	defer provider.Close()
	skips := &gaspSkipRecord{}
	for {
		// The shared page loop (federation_gasp_page.go) completes the page past
		// an item this node cannot admit, including an output the peer reports as
		// oversize or permanently unavailable, which the tracker has recorded.
		if err := syncAdmissionGASPPage(ctx, eng, provider, nodeCache, concurrency, logger, logPrefix, skips); err != nil {
			return cursor, err
		}
		pageCursor, _, hasNext := cursorRemote.Page()
		if !hasNext {
			logger.Info(logPrefix + " Sync completed")
			return cursor, nil
		}
		// A cursor that does not move strictly forward in the server's order is
		// that peer failing the pull (a cycling or backward resume would
		// otherwise spin to the run deadline): end it unsaved so the pair backs off.
		if !pageCursor.laterThan(cursor) {
			return cursor, errMemberCursorNotAdvancing
		}
		if err := cursors.UpdateMemberSyncCursor(ctx, peer, topic, pageCursor.Score, pageCursor.After); err != nil {
			return cursor, err
		}
		cursor = pageCursor
		cursorRemote.Commit(cursor)
		provider.LastInteraction = cursor.Score
		oversizeSkipping.ResetRemembered()
		unavailableSkipping.ResetRemembered()
	}
}

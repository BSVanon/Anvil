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

var errMemberGASPFallbackStalled = errors.New("canonical named-peer fallback stalled on full page")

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
}

type memberCursorRemote struct {
	gasp.Remote
	endpoint, topic string
	client          util.HTTPClient

	mu          sync.Mutex
	cursor      memberSyncCursor
	pageCursor  memberSyncCursor
	pageSize    int
	pageHasNext bool
}

func (r *memberCursorRemote) GetInitialResponse(ctx context.Context, request *gasp.InitialRequest) (*gasp.InitialResponse, error) {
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
	r.mu.Lock()
	r.pageCursor, r.pageSize, r.pageHasNext = pageCursor, len(wire.UTXOList), len(wire.UTXOList) > 0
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

type pageTrackingRemote struct {
	gasp.Remote
	mu       sync.Mutex
	pageSize int
}

func (r *pageTrackingRemote) GetInitialResponse(ctx context.Context, request *gasp.InitialRequest) (*gasp.InitialResponse, error) {
	response, err := r.Remote.GetInitialResponse(ctx, request)
	r.mu.Lock()
	if response == nil {
		r.pageSize = 0
	} else {
		r.pageSize = len(response.UTXOList)
	}
	r.mu.Unlock()
	return response, err
}

func (r *pageTrackingRemote) PageSize() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pageSize
}

func syncMemberGASPPages(ctx context.Context, eng *engine.Engine, topic, peer, endpoint string, concurrency int, cursor memberSyncCursor, client util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker, cursors memberSyncCursorStorage) (memberSyncCursor, error) {
	logPrefix := "[GASP Sync of " + topic + " with " + peer + "]"
	if tracker == nil {
		tracker = gaspstatus.New(0)
	}
	base := engine.NewOverlayGASPRemote(endpoint, topic, client, 8)
	cursorRemote := &memberCursorRemote{Remote: base, endpoint: endpoint, topic: topic, client: client, cursor: cursor}
	oversizeSkipping := newOversizeSkippingRemote(cursorRemote, peer, topic, tracker)
	unavailableSkipping := newUnavailableSkippingRemote(oversizeSkipping, peer, topic, tracker)
	provider := gasp.NewGASP(gasp.Params{Storage: v3engine.NewGASPStorage(topic, eng, nil), Remote: unavailableSkipping,
		LastInteraction: cursor.Score, LogPrefix: &logPrefix, Unidirectional: true, Concurrency: concurrency, Topic: topic})
	defer provider.Close()
	for {
		if err := provider.Sync(ctx, peer, engine.DefaultGASPSyncLimit); err != nil {
			var oversize *memberGASPOversizeError
			if errors.As(err, &oversize) && oversize.remembered {
				provider.LastInteraction = cursor.Score
				continue
			}
			var unavailable *permanentlyUnavailableError
			if errors.As(err, &unavailable) && unavailable.remembered {
				provider.LastInteraction = cursor.Score
				continue
			}
			return cursor, err
		}
		pageCursor, pageSize, hasNext := cursorRemote.Page()
		if !hasNext || pageSize == 0 {
			logger.Info(logPrefix + " Sync completed")
			return cursor, nil
		}
		if pageCursor.equal(cursor) {
			return cursor, errors.New("member sync page cursor did not advance")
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

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/util"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	memberGASPUnauthorizedCode        = "ERR_GASP_MEMBER_UNAUTHORIZED"
	memberGASPForbiddenCode           = "ERR_GASP_MEMBER_FORBIDDEN"
	memberGASPProbeTimeout            = 5 * time.Second
	memberBRC31AuthErrorResponseBytes = 64 * 1024
	memberBRC31AuthResponseBytes      = 1 * 1024 * 1024
)

type brc31HTTPClient struct {
	fetch *authhttp.AuthFetch
}

func newBRC31HTTPClient(wallet sdkwallet.Interface, logger *slog.Logger) util.HTTPClient {
	client := &http.Client{Transport: memberGASPResponseCapTransport{base: netguard.OverlayTransport(netguard.TrustedTransport(netguard.Options{}))}}
	raw := &brc31HTTPClient{fetch: authhttp.New(wallet, authhttp.WithHttpClient(client), authhttp.WithLogger(logger))}
	return memberGASPResponseCapClient{base: raw}
}

type memberGASPResponseCapTransport struct{ base http.RoundTripper }

func (t memberGASPResponseCapTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(request.URL.Path, "/requestForeignGASPNode") {
		response.Body = http.MaxBytesReader(nil, response.Body, v3engine.MaxSignedMemberGASPNodeResponseBytes)
	}
	if strings.HasSuffix(request.URL.Path, "/.well-known/auth") {
		limit := int64(memberBRC31AuthResponseBytes)
		if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
			limit = memberBRC31AuthErrorResponseBytes
		}
		response.Body = http.MaxBytesReader(nil, response.Body, limit)
	}
	return response, nil
}

type memberGASPResponseCapClient struct{ base util.HTTPClient }

func (c memberGASPResponseCapClient) Do(request *http.Request) (*http.Response, error) {
	response, err := c.base.Do(request)
	capMemberGASPNodeResponse(request, response, err)
	return response, err
}

func capMemberGASPNodeResponse(request *http.Request, response *http.Response, err error) {
	if err == nil && strings.HasSuffix(request.URL.Path, "/requestForeignGASPNode") {
		response.Body = http.MaxBytesReader(nil, response.Body, v3engine.MaxMemberGASPNodeResponseBytes)
	}
}

func (c *brc31HTTPClient) Do(req *http.Request) (*http.Response, error) {
	var body []byte
	var err error
	if req.Body != nil {
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	headers := make(map[string]string, len(req.Header))
	for name := range req.Header {
		headers[name] = req.Header.Get(name)
	}
	return c.fetch.Fetch(req.Context(), req.URL.String(), &authhttp.SimplifiedFetchRequestOptions{
		Method: req.Method, Headers: headers, Body: body,
	})
}

func memberGASPEndpoint(peer string) string {
	return strings.TrimRight(peer, "/") + "/member"
}

func runNamedPeerGASPSyncWithTimeout(
	ctx context.Context,
	eng *engine.Engine,
	peers []string,
	wallet sdkwallet.Interface,
	logger *slog.Logger,
	intervalSecs, runTimeoutSecs int,
	tracker *gaspstatus.Tracker,
) {
	if intervalSecs <= 0 {
		intervalSecs = 1800
	}
	if runTimeoutSecs <= 0 {
		runTimeoutSecs = defaultGASPSyncRunTimeoutSecs
	}
	authClient := newBRC31HTTPClient(wallet, logger)
	run := func() error {
		runCtx, cancel := context.WithTimeout(ctx, time.Duration(runTimeoutSecs)*time.Second)
		defer cancel()
		return netguard.Contain(logger, "StartMemberGASPSync", func() error {
			return syncNamedPeersOnce(runCtx, eng, peers, authClient, http.DefaultClient, logger, tracker)
		})
	}
	if err := run(); err != nil {
		logger.Error("initial StartGASPSync failed", "error", err)
	} else if tracker != nil {
		tracker.RecordSuccess()
	}
	logger.Info("GASPSync loop started", "interval_secs", intervalSecs)
	ticker := time.NewTicker(time.Duration(intervalSecs) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := run(); err != nil {
				logger.Error("StartGASPSync failed", "error", err)
			} else if tracker != nil {
				tracker.RecordSuccess()
			}
		}
	}
}

func syncNamedPeersOnce(ctx context.Context, eng *engine.Engine, peers []string, authClient, plainClient util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker) error {
	var firstErr error
	for topic := range eng.ListTopicManagers() {
		concurrency := eng.SyncConfiguration[topic].Concurrency
		for _, peer := range peers {
			if err := syncNamedPeer(ctx, eng, topic, peer, concurrency, authClient, plainClient, logger, tracker); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func syncNamedPeer(ctx context.Context, eng *engine.Engine, topic, peer string, concurrency int, authClient, plainClient util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker) error {
	cursors, ok := eng.Storage.(memberSyncCursorStorage)
	if !ok {
		return errors.New("member sync cursor storage unavailable")
	}
	lastInteraction, after, err := cursors.GetMemberSyncCursor(ctx, peer, topic)
	if err != nil {
		return err
	}
	_, err = syncMemberGASPPages(ctx, eng, topic, peer, memberGASPEndpoint(peer), concurrency, memberSyncCursor{Score: lastInteraction, After: after}, authClient, logger, tracker, cursors)
	if err == nil {
		clearMemberRefusal(tracker, peer)
		return nil
	}
	status := gaspHTTPStatus(err)
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		code := memberGASPUnauthorizedCode
		if status == http.StatusForbidden {
			code = memberGASPForbiddenCode
		}
		if tracker != nil {
			tracker.RecordPeerRefusal(peer, code)
		}
		logger.Warn("named peer member GASP refused", "peer", peer, "topic", topic, "code", code)
		return errors.New(code)
	}
	if !memberGASPRouteAbsent(ctx, peer, plainClient) {
		return err
	}
	fallbackPeer := peer + "#anvil-public-fallback"
	fallbackCursor, cursorErr := eng.Storage.GetLastInteraction(ctx, fallbackPeer, topic)
	if cursorErr != nil {
		return cursorErr
	}
	logger.Info("named peer lacks member GASP route; using canonical route for this run", "peer", peer, "code", "GASP_MEMBER_ROUTE_NOT_FOUND")
	boundedPlainClient := memberGASPResponseCapClient{base: plainClient}
	_, fallbackErr := syncCanonicalGASPPages(ctx, eng, topic, peer, fallbackPeer, strings.TrimRight(peer, "/"), concurrency, fallbackCursor, boundedPlainClient, logger, tracker)
	return fallbackErr
}

func memberGASPRouteAbsent(ctx context.Context, peer string, client util.HTTPClient) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodOptions, memberGASPEndpoint(peer)+"/requestSyncResponse", nil)
	if err != nil {
		return false
	}
	request.Header.Set("Access-Control-Request-Method", http.MethodPost)
	probeClient := client
	if httpClient, ok := client.(*http.Client); ok {
		clone := *httpClient
		clone.Timeout = memberGASPProbeTimeout
		clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		probeClient = &clone
	}
	response, err := probeClient.Do(request)
	if err != nil {
		return false
	}
	if response.Body != nil {
		_ = response.Body.Close()
	}
	return response.StatusCode == http.StatusNotFound
}

func syncCanonicalGASPPages(ctx context.Context, eng *engine.Engine, topic, peer, cursorPeer, endpoint string, concurrency int, lastInteraction float64, client util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker) (float64, error) {
	logPrefix := "[GASP Sync of " + topic + " with " + peer + "]"
	base := engine.NewOverlayGASPRemote(endpoint, topic, client, 8)
	unavailableSkipping := newUnavailableSkippingRemote(base, peer, topic, tracker)
	provider := gasp.NewGASP(gasp.Params{ //nolint:contextcheck // mirrors upstream's worker lifecycle
		Storage:         v3engine.NewGASPStorage(topic, eng, nil),
		Remote:          unavailableSkipping,
		LastInteraction: lastInteraction, LogPrefix: &logPrefix,
		Unidirectional: true, Concurrency: concurrency, Topic: topic,
	})
	defer provider.Close()
	cursor := lastInteraction
	for {
		previous := provider.LastInteraction
		if err := provider.Sync(ctx, peer, engine.DefaultGASPSyncLimit); err != nil {
			var unavailable *permanentlyUnavailableError
			if errors.As(err, &unavailable) && unavailable.remembered {
				provider.LastInteraction = cursor
				continue
			}
			return cursor, err
		}
		pageMax, pageSize := unavailableSkipping.Page()
		if provider.LastInteraction <= previous {
			if pageMax > previous {
				provider.LastInteraction = pageMax
			} else if pageSize >= int(engine.DefaultGASPSyncLimit) {
				if tracker.RecordFallbackStall(peer, topic) {
					logger.Warn("canonical named-peer fallback stalled on a full equal-score page", "peer", peer, "topic", topic)
				}
				return cursor, errMemberGASPFallbackStalled
			} else {
				logger.Info(logPrefix + " Sync completed")
				return provider.LastInteraction, nil
			}
		}
		if err := eng.Storage.UpdateLastInteraction(ctx, cursorPeer, topic, provider.LastInteraction); err != nil {
			logger.Error("Failed to update last interaction", "topic", topic, "peer", peer, "error", err)
		}
		cursor = provider.LastInteraction
		unavailableSkipping.ResetRemembered()
	}
}

func gaspHTTPStatus(err error) int {
	var httpErr *util.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode
	}
	return 0
}

func clearMemberRefusal(tracker *gaspstatus.Tracker, peer string) {
	if tracker != nil {
		tracker.ClearPeerRefusal(peer)
	}
}

func memberGASPHealthWarning(namedPeers, allowedPeers []string, tracker *gaspstatus.Tracker) string {
	warnings := make([]string, 0, 3)
	if len(namedPeers) > 0 && len(allowedPeers) == 0 {
		warnings = append(warnings, "overlay.named_peers is set but mesh.allowed_peers is empty; named peers cannot receive protected outputs")
	}
	if tracker != nil {
		if warning := tracker.PeerRefusalWarning(); warning != "" {
			warnings = append(warnings, warning)
		}
		if warning := tracker.OversizeSkipWarning(); warning != "" {
			warnings = append(warnings, warning)
		}
		if warning := tracker.UnavailableSkipWarning(); warning != "" {
			warnings = append(warnings, warning)
		}
	}
	return strings.Join(warnings, "; ")
}

var _ util.HTTPClient = (*brc31HTTPClient)(nil)

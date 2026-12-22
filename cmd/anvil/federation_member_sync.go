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
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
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
	intervalSecs, runTimeoutSecs, backoffMaxSecs int,
	tracker *gaspstatus.Tracker,
) {
	if intervalSecs <= 0 {
		intervalSecs = 1800
	}
	if runTimeoutSecs <= 0 {
		runTimeoutSecs = defaultGASPSyncRunTimeoutSecs
	}
	authClient := newBRC31HTTPClient(wallet, logger)
	backoff := newGASPSyncBackoff(intervalSecs, backoffMaxSecs)
	run := func(initial bool) {
		runGASPOnce(ctx, logger, tracker, "StartMemberGASPSync", runTimeoutSecs, initial, func(runCtx context.Context, stats *gaspRunStats) error {
			return syncNamedPeersRun(runCtx, eng, peers, authClient, http.DefaultClient, logger, tracker, backoff, stats)
		})
	}
	run(true)
	logger.Info("GASPSync loop started", "interval_secs", intervalSecs)
	ticker := time.NewTicker(time.Duration(intervalSecs) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run(false)
		}
	}
}

// syncNamedPeersOnce pulls every hosted topic from every named peer. A pair in
// its backoff window is skipped without a request; that is the backoff doing
// its job, so it neither fails the run nor logs at error level. It is counted
// in stats, though: a run in which no pair that was due actually pulled is not
// a fresh sync (recordGASPRun). A run whose context ends stops at once and
// reports it, without recording the pairs it never reached.
func syncNamedPeersOnce(ctx context.Context, eng *engine.Engine, peers []string, authClient, plainClient util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker, backoff *peerhygiene.SyncBackoff) error {
	return syncNamedPeersRun(ctx, eng, peers, authClient, plainClient, logger, tracker, backoff, &gaspRunStats{})
}

func syncNamedPeersRun(ctx context.Context, eng *engine.Engine, peers []string, authClient, plainClient util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker, backoff *peerhygiene.SyncBackoff, stats *gaspRunStats) (firstErr error) {
	var decisions gaspDecisionRuns
	defer func() { decisions.merge(stats, &firstErr) }()
	for topic := range eng.ListTopicManagers() {
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return firstErr
		}
		pull := func(ctx context.Context, stats *gaspRunStats) (error, bool) {
			return syncNamedTopic(ctx, eng, peers, authClient, plainClient, logger, tracker, backoff, stats, topic), false
		}
		if !decisions.start(ctx, eng, topic, logger, "StartMemberGASPSync", pull) {
			err, _ := pull(ctx, stats)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func syncNamedTopic(ctx context.Context, eng *engine.Engine, peers []string, authClient, plainClient util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker, backoff *peerhygiene.SyncBackoff, stats *gaspRunStats, topic string) error {
	if gaspAdmissionPaused(eng, topic) {
		stats.note(true, nil)
		return nil
	}
	if gate := gaspTopicQuotaGateFrom(ctx); gate != nil {
		skip, err := gate.skip(topic, logger)
		if err != nil {
			logger.Warn("GASP topic quota check failed", "topic", topic, "error", err)
			return err
		}
		if skip {
			stats.noteQuotaSkip()
			return nil
		}
	}
	concurrency := eng.SyncConfiguration[topic].Concurrency
	logger.Info("GASP sync topic", "topic", topic, "peers", len(peers))
	var firstErr error
	completed := 0
	for _, peer := range peers {
		if gaspAdmissionPaused(eng, topic) {
			stats.note(true, nil)
			break
		}
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		skipped, err := runBackedOffGASPPull(ctx, backoff, logger, peer, topic, func() (bool, error) {
			return syncNamedPeerProgress(ctx, eng, topic, peer, concurrency, authClient, plainClient, logger, tracker)
		})
		stats.note(skipped, err)
		if !skipped && err == nil {
			completed++
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if completed == len(peers) {
		tracker.RecordTopicSuccess(topic)
	}
	return firstErr
}

func syncNamedPeer(ctx context.Context, eng *engine.Engine, topic, peer string, concurrency int, authClient, plainClient util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker) error {
	_, err := syncNamedPeerProgress(ctx, eng, topic, peer, concurrency, authClient, plainClient, logger, tracker)
	return err
}

// syncNamedPeerProgress is one named-peer pull. It also reports whether the
// pull moved the pair's stored cursor, which the backoff counts as progress
// even when a later page failed.
func syncNamedPeerProgress(ctx context.Context, eng *engine.Engine, topic, peer string, concurrency int, authClient, plainClient util.HTTPClient, logger *slog.Logger, tracker *gaspstatus.Tracker) (bool, error) {
	cursors, ok := eng.Storage.(memberSyncCursorStorage)
	if !ok {
		return false, errors.New("member sync cursor storage unavailable")
	}
	lastInteraction, after, err := cursors.GetMemberSyncCursor(ctx, peer, topic)
	if err != nil {
		return false, err
	}
	start := memberSyncCursor{Score: lastInteraction, After: after}
	reached, err := syncMemberGASPPages(ctx, eng, topic, peer, memberGASPEndpoint(peer), concurrency, start, authClient, logger, tracker, cursors)
	progressed := !reached.equal(start)
	if err == nil {
		clearMemberRefusal(tracker, peer)
		return progressed, nil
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
		return progressed, errors.New(code)
	}
	if errors.Is(err, errGASPPageCapacity) || !memberGASPRouteAbsent(ctx, peer, plainClient) {
		return progressed, err
	}
	fallbackPeer := peer + "#anvil-public-fallback"
	fallbackCursor, cursorErr := eng.Storage.GetLastInteraction(ctx, fallbackPeer, topic)
	if cursorErr != nil {
		return progressed, cursorErr
	}
	logger.Info("named peer lacks member GASP route; using canonical route for this run", "peer", peer, "code", "GASP_MEMBER_ROUTE_NOT_FOUND")
	boundedPlainClient := memberGASPResponseCapClient{base: plainClient}
	fallbackReached, fallbackErr := syncCanonicalGASPPages(ctx, eng, topic, peer, fallbackPeer, strings.TrimRight(peer, "/"), concurrency, fallbackCursor, boundedPlainClient, logger, tracker)
	return progressed || fallbackReached > fallbackCursor, fallbackErr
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
	ctx = withGASPDependency4xxMemo(ctx)
	ctx = withGASPDependencyPeer(ctx, gaspRemoteHost(endpoint))
	base := newGASPPeerRateRemote(engine.NewOverlayGASPRemote(endpoint, topic, client, 8), endpoint, gaspPeerRequestLimiterFrom(ctx))
	unavailableSkipping := newUnavailableSkippingRemote(base, peer, topic, tracker)
	nodeCache := newGASPNodeCacheRemote(unavailableSkipping)
	provider := gasp.NewGASP(gasp.Params{ //nolint:contextcheck // mirrors upstream's worker lifecycle
		Storage:         newNodeStateGASPStorage(v3engine.NewGASPStorage(topic, eng, nil, v3engine.WithGASPGraphRebuildBytes(gaspGraphLimitsFrom(ctx).bytes))),
		Remote:          nodeCache,
		LastInteraction: lastInteraction, LogPrefix: &logPrefix,
		Unidirectional: true, Concurrency: concurrency, Topic: topic,
	})
	ctx = withGASPRootPrecheck(ctx, newGASPRootPrecheck(eng, topic))
	defer provider.Close()
	skips := &gaspSkipRecord{}
	cursor := lastInteraction
	for {
		previous := provider.LastInteraction
		// One item's failure no longer fails the page (federation_gasp_page.go),
		// so an output the peer refuses with 410 is skipped in place.
		if err := syncAdmissionGASPPage(ctx, eng, provider, nodeCache, concurrency, logger, logPrefix, skips); err != nil {
			return cursor, err
		}
		pageMax, pageSize := unavailableSkipping.Page()
		if provider.LastInteraction <= previous {
			if pageMax > previous {
				provider.LastInteraction = pageMax
			} else if pageSize >= int(engine.DefaultGASPSyncLimit) {
				if tracker.RecordFallbackStall(peer, topic) {
					message := "canonical GASP sync stalled on a full equal-score page"
					if cursorPeer != peer {
						message = "canonical named-peer fallback stalled on a full equal-score page"
					}
					logger.Warn(message, "peer", peer, "topic", topic)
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

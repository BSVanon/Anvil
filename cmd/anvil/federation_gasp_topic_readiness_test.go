package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/stretchr/testify/require"
)

const (
	readinessTopicA  = "tm_readiness_a"
	readinessTopicB  = "tm_readiness_b"
	readinessService = "ls_readiness_records"
	topicDoneHeader  = "X-Overlay-Gasp-Topic-Sync-Done"
	nodeDoneHeader   = "X-Overlay-Gasp-Initial-Sync-Done"
)

var readinessRoutes = []string{"/lookup", "/overlay/query"}

func newReadinessNode(t *testing.T, dir string) (*nodeRuntime, http.Handler) {
	t.Helper()
	topicsDir := filepath.Join(dir, "topics")
	require.NoError(t, os.MkdirAll(topicsDir, 0o750))
	a := strings.Replace(string(declaredKnobJSON(readinessTopicA, "all_outputs", "")), "ls_readiness_a", readinessService, 1)
	require.NoError(t, os.WriteFile(filepath.Join(topicsDir, readinessTopicA+".json"), []byte(a), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(topicsDir, readinessTopicB+".json"), declaredKnobJSON(readinessTopicB, "all_outputs", ""), 0o640))
	hs, err := headers.NewTestStore(filepath.Join(dir, "headers"))
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{}
	cfg.Node.DataDir = dir
	cfg.Overlay.Enabled = true
	rt := &nodeRuntime{
		cfg: cfg, logger: logger, headerStore: hs,
		broadcaster: txrelay.NewBroadcaster(txrelay.NewMempool(), nil, logger),
	}
	rt.addCleanup(func() { _ = hs.Close() })
	rt.wireOverlay()
	t.Cleanup(rt.close)
	t.Cleanup(func() { health.Default.SetDeclaredQuotaSource(nil) })
	require.Len(t, rt.declaredBoot.Loaded, 2, "%+v", rt.declaredBoot.Refused)
	srv := api.NewServer(api.ServerConfig{Logger: logger})
	t.Cleanup(srv.Close)
	rt.v3Handlers.Register(srv.Mux(), srv.CorsWrap)
	rt.legacyShim.Register(srv.Mux(), srv.CorsWrap)
	return rt, srv.Handler()
}

func readinessLookup(handler http.Handler, route, service, query string) *httptest.ResponseRecorder {
	body := `{"service":"` + service + `","query":` + query + `}`
	req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://app.example")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

func requireLookupReadiness(t *testing.T, handler http.Handler, service, query, expected string, status int) {
	t.Helper()
	for _, route := range readinessRoutes {
		w := readinessLookup(handler, route, service, query)
		require.Equal(t, status, w.Code, "%s %s: %s", route, service, w.Body.String())
		require.Equal(t, expected, w.Header().Get(topicDoneHeader), "%s %s", route, service)
	}
}

type readinessSyncClient func(*http.Request) (*http.Response, error)

func (c readinessSyncClient) Do(req *http.Request) (*http.Response, error) { return c(req) }

func TestLookupTopicReadinessSurvivesRunTimeout(t *testing.T) {
	rt, handler := newReadinessNode(t, t.TempDir())
	peer := engine.SyncConfiguration{Type: engine.SyncConfigurationPeers, Peers: []string{standardSyncPeer}, Concurrency: 1}
	client := readinessSyncClient(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("X-BSV-Topic") == readinessTopicB {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return (&emptyRecordingSyncClient{}).Do(req)
	})
	backoff := newGASPSyncBackoff(60, 60)
	runGASPOnce(t.Context(), rt.logger, rt.gaspTracker, "StartGASPSync", 1, true, func(ctx context.Context, stats *gaspRunStats) error {
		// Use an explicit order so A finishes before B uses up the deadline.
		err, stop := syncStandardTopic(ctx, rt.v3Eng, client, rt.logger, rt.gaspTracker, backoff, stats, readinessTopicA, peer)
		require.NoError(t, err)
		require.False(t, stop)
		err, _ = syncStandardTopic(ctx, rt.v3Eng, client, rt.logger, rt.gaspTracker, backoff, stats, readinessTopicB, peer)
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
		require.Equal(t, 1, stats.completed)
		require.Equal(t, 1, stats.failed)
		return err
	})
	require.False(t, rt.gaspTracker.Snapshot().InitialSyncDone)
	for _, route := range readinessRoutes {
		w := readinessLookup(handler, route, readinessService, "{}")
		require.Equal(t, "false", w.Header().Get(nodeDoneHeader), route)
	}
	requireLookupReadiness(t, handler, readinessService, "{}", "true", http.StatusOK)
	requireLookupReadiness(t, handler, "ls_readiness_b", "{}", "false", http.StatusOK)
}

func TestLookupTopicReadinessBindingsAndRestart(t *testing.T) {
	dir := t.TempDir()
	rt, handler := newReadinessNode(t, dir)
	for _, service := range []string{readinessService, "ls_readiness_b", "ls_ship", "ls_slap"} {
		query := "{}"
		if service == "ls_ship" || service == "ls_slap" {
			query = `"findAll"`
		}
		requireLookupReadiness(t, handler, service, query, "false", http.StatusOK)
	}
	requireLookupReadiness(t, handler, "ls_unknown", "{}", "", http.StatusBadRequest)

	// A peerless run covers the entries in its sync configuration.
	rt.v3Eng.SyncConfiguration = map[string]engine.SyncConfiguration{readinessTopicA: {}, "tm_ship": {}}
	require.NoError(t, syncStandardPeersOnce(t.Context(), rt.v3Eng, nil, rt.logger, rt.gaspTracker, nil))
	requireLookupReadiness(t, handler, readinessService, "{}", "true", http.StatusOK)
	requireLookupReadiness(t, handler, "ls_ship", `"findAll"`, "true", http.StatusOK)
	requireLookupReadiness(t, handler, "ls_slap", `"findAll"`, "false", http.StatusOK)
	requireLookupReadiness(t, handler, "ls_readiness_b", "{}", "false", http.StatusOK)

	rt.close()
	rt.cleanups = nil
	_, restarted := newReadinessNode(t, dir)
	requireLookupReadiness(t, restarted, readinessService, "{}", "false", http.StatusOK)
	requireLookupReadiness(t, restarted, "ls_ship", `"findAll"`, "false", http.StatusOK)
}

func TestLookupTopicReadinessNamedPeers(t *testing.T) {
	rt, handler := newReadinessNode(t, t.TempDir())
	peers := []string{"http://healthy.invalid", "http://intermittent.invalid"}
	backoff := newGASPSyncBackoff(60, 60)
	broken := true
	success := &emptyRecordingSyncClient{}
	client := readinessSyncClient(func(req *http.Request) (*http.Response, error) {
		if broken && req.URL.Host == "intermittent.invalid" && req.Header.Get("X-BSV-Topic") == readinessTopicB {
			return nil, errors.New("test peer unavailable")
		}
		return success.Do(req)
	})
	run := func() error {
		return syncNamedPeersOnce(t.Context(), rt.v3Eng, peers, client, client, rt.logger, rt.gaspTracker, backoff)
	}
	require.Error(t, run())
	requireLookupReadiness(t, handler, readinessService, "{}", "true", http.StatusOK)
	requireLookupReadiness(t, handler, "ls_readiness_b", "{}", "false", http.StatusOK)
	broken = false
	require.NoError(t, run()) // The failed pair is still in backoff.
	requireLookupReadiness(t, handler, "ls_readiness_b", "{}", "false", http.StatusOK)
	require.True(t, backoff.Clear(peers[1], readinessTopicB))
	require.NoError(t, run())
	requireLookupReadiness(t, handler, "ls_readiness_b", "{}", "true", http.StatusOK)
	broken = true
	require.Error(t, run())
	requireLookupReadiness(t, handler, "ls_readiness_b", "{}", "true", http.StatusOK)
}

type readinessResponse struct {
	Route  string
	Status int
	Header http.Header
	Body   string
}

func TestLookupTopicReadinessWire(t *testing.T) {
	rt, handler := newReadinessNode(t, t.TempDir())
	rt.v3Eng.SyncConfiguration = map[string]engine.SyncConfiguration{readinessTopicA: {}}
	rt.gaspTracker.MarkEnabled()
	runGASPOnce(t.Context(), rt.logger, rt.gaspTracker, "StartGASPSync", 3, true, func(ctx context.Context, stats *gaspRunStats) error {
		return syncStandardPeersRun(ctx, rt.v3Eng, nil, rt.logger, rt.gaspTracker, nil, stats)
	})

	// Fix the last-sync timestamp so full response bytes can be compared.
	snapshot := rt.gaspTracker.Snapshot()
	snapshot.LastSyncUnix = 1700000000
	rt.v3Handlers.SyncStatus = func() gaspstatus.Snapshot { return snapshot }
	legacySnapshot := rt.legacyShim.SyncStatus()
	legacySnapshot.GASPLastSyncUnix = snapshot.LastSyncUnix
	rt.legacyShim.SyncStatus = func() legacyshim.OverlaySyncStatus { return legacySnapshot }

	var got []readinessResponse
	for _, route := range readinessRoutes {
		w := readinessLookup(handler, route, readinessService, "{}")
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", route, w.Body.String())
		got = append(got, readinessResponse{route, w.Code, w.Result().Header, w.Body.String()})
	}
	// Use ANVIL_LOOKUP_WIRE_FIXTURE to capture these routes from the base commit.
	if path := os.Getenv("ANVIL_LOOKUP_WIRE_FIXTURE"); path != "" {
		encoded, err := json.MarshalIndent(got, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, append(encoded, '\n'), 0o600))
		return
	}
	baseline, err := os.ReadFile("testdata/lookup_readiness_7eb4e39e.json")
	require.NoError(t, err)
	var want []readinessResponse
	require.NoError(t, json.Unmarshal(baseline, &want))
	for _, response := range want {
		response.Header.Set(topicDoneHeader, "true")
		allowed := response.Header.Get("Access-Control-Allow-Headers")
		response.Header.Set("Access-Control-Allow-Headers", strings.Replace(allowed,
			"X-Overlay-Cursor, ", "X-Overlay-Cursor, X-Overlay-Want-Complete, ", 1))
		exposed := response.Header.Get("Access-Control-Expose-Headers")
		exposed = strings.Replace(exposed,
			"X-Overlay-Gasp-Interval-Secs, ", "X-Overlay-Gasp-Interval-Secs, "+topicDoneHeader+", ", 1)
		exposed = strings.Replace(exposed,
			"X-Overlay-Omitted, ", "X-Overlay-Omitted, X-Overlay-Complete, X-Overlay-Total, ", 1)
		response.Header.Set("Access-Control-Expose-Headers", exposed)
	}
	require.Equal(t, want, got)
}

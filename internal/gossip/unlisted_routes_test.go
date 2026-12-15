package gossip_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

type publicRouteFixture struct {
	key        string
	method     string
	target     string
	body       []byte
	headers    map[string]string
	stream     bool
	wantEvent  bool
	wantStatus int
}

func publicRouteFixtureTable(fixture *unlistedSurfaceFixture) []publicRouteFixture {
	topicsJSON, _ := json.Marshal(fixture.overlay.tagged.Topics)
	return []publicRouteFixture{
		{key: "POST /submit", method: http.MethodPost, target: "/submit", body: fixture.overlay.tagged.Beef, headers: map[string]string{"Content-Type": "application/octet-stream", "x-topics": string(topicsJSON)}, wantStatus: http.StatusOK},
		{key: "POST /lookup", method: http.MethodPost, target: "/lookup", body: fixture.overlay.lookupBody, headers: map[string]string{"Content-Type": "application/json"}, wantStatus: http.StatusOK},
		{key: "GET /listTopicManagers", method: http.MethodGet, target: "/listTopicManagers", wantStatus: http.StatusOK},
		{key: "GET /listLookupServiceProviders", method: http.MethodGet, target: "/listLookupServiceProviders", wantStatus: http.StatusOK},
		{key: "POST /arc-ingest", method: http.MethodPost, target: "/arc-ingest", body: fixture.overlay.arcBody, headers: map[string]string{"Content-Type": "application/json"}, wantStatus: http.StatusOK},
		{key: "POST /requestSyncResponse", method: http.MethodPost, target: "/requestSyncResponse", body: []byte(`{"version":1,"since":0}`), headers: map[string]string{"Content-Type": "application/json", "X-BSV-Topic": "tm_uhrp"}, wantStatus: http.StatusOK},
		{key: "POST /requestForeignGASPNode", method: http.MethodPost, target: "/requestForeignGASPNode", body: fixture.overlay.foreignBody, headers: map[string]string{"Content-Type": "application/json", "X-BSV-Topic": "tm_uhrp"}, wantStatus: http.StatusOK},
		{key: "POST /overlay/submit", method: http.MethodPost, target: "/overlay/submit", body: fixture.overlay.tagged.Beef, headers: map[string]string{"Content-Type": "application/octet-stream", "X-Topics": string(topicsJSON)}, wantStatus: http.StatusOK},
		{key: "POST /overlay/query", method: http.MethodPost, target: "/overlay/query", body: fixture.overlay.lookupBody, headers: map[string]string{"Content-Type": "application/json"}, wantStatus: http.StatusOK},
		{key: "GET /overlay/topics", method: http.MethodGet, target: "/overlay/topics", wantStatus: http.StatusOK},
		{key: "GET /overlay/services", method: http.MethodGet, target: "/overlay/services", wantStatus: http.StatusOK},
		{key: "GET /{$}", method: http.MethodGet, target: "/", wantStatus: http.StatusOK},
		{key: "GET /status", method: http.MethodGet, target: "/status", wantStatus: http.StatusOK},
		{key: "GET /stats", method: http.MethodGet, target: "/stats", wantStatus: http.StatusOK},
		{key: "GET /mesh/status", method: http.MethodGet, target: "/mesh/status", wantStatus: http.StatusOK},
		{key: "GET /mesh/nodes", method: http.MethodGet, target: "/mesh/nodes", wantStatus: http.StatusOK},
		{key: "GET /headers/tip", method: http.MethodGet, target: "/headers/tip", wantStatus: http.StatusOK},
		{key: "GET /headers/range", method: http.MethodGet, target: "/headers/range?from=0&count=1", wantStatus: http.StatusOK},
		{key: "GET /findHeaderHexForHeight", method: http.MethodGet, target: "/findHeaderHexForHeight?height=0", wantStatus: http.StatusOK},
		{key: "GET /findHeaderHexForBlockHash", method: http.MethodGet, target: "/findHeaderHexForBlockHash?hash=" + fixture.headerHash, wantStatus: http.StatusOK},
		{key: "GET /getPresentHeight", method: http.MethodGet, target: "/getPresentHeight", wantStatus: http.StatusOK},
		{key: "GET /getChain", method: http.MethodGet, target: "/getChain", wantStatus: http.StatusOK},
		{key: "GET /getInfo", method: http.MethodGet, target: "/getInfo", wantStatus: http.StatusOK},
		{key: "GET /findChainTipHeaderHex", method: http.MethodGet, target: "/findChainTipHeaderHex", wantStatus: http.StatusOK},
		{key: "GET /findChainTipHashHex", method: http.MethodGet, target: "/findChainTipHashHex", wantStatus: http.StatusOK},
		{key: "GET /getHeaders", method: http.MethodGet, target: "/getHeaders?height=0&count=1", wantStatus: http.StatusOK},
		{key: "GET /chaintracks/v2/network", method: http.MethodGet, target: "/chaintracks/v2/network", wantStatus: http.StatusOK},
		{key: "GET /chaintracks/v2/tip", method: http.MethodGet, target: "/chaintracks/v2/tip", wantStatus: http.StatusOK},
		{key: "GET /chaintracks/v2/tip.bin", method: http.MethodGet, target: "/chaintracks/v2/tip.bin", wantStatus: http.StatusOK},
		{key: "GET /chaintracks/v2/tip/stream", method: http.MethodGet, target: "/chaintracks/v2/tip/stream", stream: true, wantStatus: http.StatusOK},
		{key: "GET /chaintracks/v2/reorg/stream", method: http.MethodGet, target: "/chaintracks/v2/reorg/stream", stream: true, wantStatus: http.StatusOK},
		{key: "GET /chaintracks/v2/height", method: http.MethodGet, target: "/chaintracks/v2/height", wantStatus: http.StatusOK},
		{key: "GET /chaintracks/v2/header/height/{height}", method: http.MethodGet, target: "/chaintracks/v2/header/height/0", wantStatus: http.StatusOK},
		{key: "GET /chaintracks/v2/header/hash/{hash}", method: http.MethodGet, target: "/chaintracks/v2/header/hash/" + fixture.headerHash, wantStatus: http.StatusOK},
		{key: "GET /chaintracks/v2/headers", method: http.MethodGet, target: "/chaintracks/v2/headers?height=0&count=1", wantStatus: http.StatusOK},
		{key: "GET /chaintracks/v2/headers.bin", method: http.MethodGet, target: "/chaintracks/v2/headers.bin?height=0&count=1", wantStatus: http.StatusOK},
		{key: "GET /tx/{txid}/beef", method: http.MethodGet, target: "/tx/" + fixture.beefTxID + "/beef", wantStatus: http.StatusOK},
		{key: "GET /tx/{txid}/status", method: http.MethodGet, target: "/tx/" + fixture.beefTxID + "/status", wantStatus: http.StatusOK},
		{key: "GET /tx/{txid}/{vout}/spent", method: http.MethodGet, target: "/tx/" + fixture.beefTxID + "/0/spent", wantStatus: http.StatusOK},
		{key: "GET /data", method: http.MethodGet, target: "/data?topic=" + surfaceTopic, wantStatus: http.StatusOK},
		{key: "GET /data/subscribe", method: http.MethodGet, target: "/data/subscribe?topic=" + surfaceTopic, stream: true, wantEvent: true, wantStatus: http.StatusOK},
		{key: "GET /overlay/lookup", method: http.MethodGet, target: "/overlay/lookup?topic=surface:overlay", wantStatus: http.StatusOK},
		{key: "GET /topics", method: http.MethodGet, target: "/topics", wantStatus: http.StatusOK},
		{key: "GET /topics/{topic...}", method: http.MethodGet, target: "/topics/" + surfaceTopic, wantStatus: http.StatusOK},
		{key: "GET /identity/{pubkey}", method: http.MethodGet, target: "/identity/" + fixture.visibleIdentity, wantStatus: http.StatusOK},
		{key: "GET /.well-known/x402", method: http.MethodGet, target: "/.well-known/x402", wantStatus: http.StatusOK},
		{key: "GET /.well-known/x402-info", method: http.MethodGet, target: "/.well-known/x402-info", wantStatus: http.StatusOK},
		{key: "GET /.well-known/anvil", method: http.MethodGet, target: "/.well-known/anvil", wantStatus: http.StatusOK},
		{key: "GET /.well-known/identity", method: http.MethodGet, target: "/.well-known/identity", wantStatus: http.StatusOK},
		{key: "GET /app/{name}", method: http.MethodGet, target: "/app/sweep", wantStatus: http.StatusOK},
		{key: "GET /explorer", method: http.MethodGet, target: "/explorer", wantStatus: http.StatusOK},
		{key: "GET /content/{origin}", method: http.MethodGet, target: "/content/" + fixture.contentOrigin, wantStatus: http.StatusOK},
		{key: "GET /content/{origin}/{path...}", method: http.MethodGet, target: "/content/" + fixture.directoryOrigin + "/", wantStatus: http.StatusOK},
		{key: "GET /mempool/watch", method: http.MethodGet, target: "/mempool/watch", wantStatus: http.StatusOK},
		{key: "GET /mempool/watch/history", method: http.MethodGet, target: "/mempool/watch/history?address=fixture", wantStatus: http.StatusOK},
		{key: "GET /mempool/watch/subscribe", method: http.MethodGet, target: "/mempool/watch/subscribe", stream: true, wantStatus: http.StatusOK},
	}
}

func runPublicRouteSweep(t *testing.T, fixture *unlistedSurfaceFixture) {
	t.Helper()
	fixtures := publicRouteFixtureTable(fixture)
	assertRouteFixtureCoverage(t, fixtures)
	for _, route := range fixtures {
		t.Run(strings.NewReplacer("/", "_", " ", "_").Replace(route.key), func(t *testing.T) {
			runRouteFixture(t, route, fixture)
		})
	}
}

func runRouteFixture(t *testing.T, route publicRouteFixture, fixture *unlistedSurfaceFixture) {
	t.Helper()
	target, method, body, headers := route.target, route.method, route.body, route.headers
	for redirects := 0; redirects < 4; redirects++ {
		request := httptest.NewRequest(method, target, bytes.NewReader(body))
		for key, value := range headers {
			request.Header.Set(key, value)
		}
		if route.stream {
			runSurfaceStreamFixture(t, request, route, fixture)
			return
		}
		recorder := httptest.NewRecorder()
		fixture.server.Handler().ServeHTTP(recorder, request)
		responseBody := recorder.Body.String()
		assertNoPresenceSentinels(t, route.key, recorder.Header(), responseBody, fixture)
		if recorder.Code >= 300 && recorder.Code < 400 {
			location, err := recorder.Result().Location()
			if err != nil {
				t.Fatal(err)
			}
			target = request.URL.ResolveReference(location).RequestURI()
			method, body, headers = http.MethodGet, nil, nil
			continue
		}
		if recorder.Code != route.wantStatus || recorder.Code < 200 || recorder.Code >= 300 {
			t.Fatalf("%s status = %d, want %d: %s", route.key, recorder.Code, route.wantStatus, responseBody)
		}
		return
	}
	t.Fatalf("%s exceeded redirect bound", route.key)
}

func runSurfaceStreamFixture(t *testing.T, request *http.Request, route publicRouteFixture, fixture *unlistedSurfaceFixture) {
	t.Helper()
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	request = request.WithContext(ctx)
	recorder := newSurfaceStreamRecorder(route.wantEvent)
	done := make(chan struct{})
	go func() {
		fixture.server.Handler().ServeHTTP(recorder, request)
		close(done)
	}()
	select {
	case <-recorder.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE response headers")
	}
	if route.wantEvent {
		ticker := time.NewTicker(10 * time.Millisecond)
		deadline := time.NewTimer(2 * time.Second)
		received := false
		for !received {
			fixture.server.NotifyEnvelope(&envelope.Envelope{
				Type: "data", Topic: surfaceTopic, Payload: surfacePayload,
				Pubkey: fixture.visibleIdentity, Timestamp: time.Now().Unix(),
			})
			select {
			case <-recorder.event:
				received = true
			case <-ticker.C:
			case <-deadline.C:
				ticker.Stop()
				t.Fatal("timed out waiting for one SSE event")
			}
		}
		ticker.Stop()
		deadline.Stop()
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE handler did not stop after cancellation")
	}
	if recorder.Code != route.wantStatus {
		t.Fatalf("%s status = %d, want %d", route.key, recorder.Code, route.wantStatus)
	}
	body := recorder.Body.String()
	if route.wantEvent && !strings.Contains(body, surfacePayload) {
		t.Fatalf("SSE event body = %q, want payload sentinel", body)
	}
	assertNoPresenceSentinels(t, route.key, recorder.Header(), body, fixture)
}

type surfaceStreamRecorder struct {
	*httptest.ResponseRecorder
	started   chan struct{}
	event     chan struct{}
	startOnce sync.Once
	eventOnce sync.Once
	wantEvent bool
}

func newSurfaceStreamRecorder(wantEvent bool) *surfaceStreamRecorder {
	return &surfaceStreamRecorder{
		ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{}),
		event: make(chan struct{}), wantEvent: wantEvent,
	}
}

func (recorder *surfaceStreamRecorder) WriteHeader(status int) {
	recorder.ResponseRecorder.WriteHeader(status)
	recorder.startOnce.Do(func() { close(recorder.started) })
}

func (recorder *surfaceStreamRecorder) Write(data []byte) (int, error) {
	written, err := recorder.ResponseRecorder.Write(data)
	recorder.startOnce.Do(func() { close(recorder.started) })
	if recorder.wantEvent && bytes.Contains(data, []byte("data: ")) {
		recorder.eventOnce.Do(func() { close(recorder.event) })
	}
	return written, err
}

func (recorder *surfaceStreamRecorder) Flush() {
	recorder.ResponseRecorder.Flush()
	recorder.startOnce.Do(func() { close(recorder.started) })
}

func assertRouteFixtureCoverage(t *testing.T, fixtures []publicRouteFixture) {
	t.Helper()
	registered := registeredSweepRoutes(t)
	fixtureSet := make(map[string]struct{}, len(fixtures))
	for _, fixture := range fixtures {
		if _, duplicate := fixtureSet[fixture.key]; duplicate {
			t.Fatalf("duplicate route fixture %q", fixture.key)
		}
		fixtureSet[fixture.key] = struct{}{}
	}
	for _, route := range routesMissingFixtures(registered, fixtureSet) {
		t.Errorf("registered public route %q has no valid 2xx fixture", route)
	}
	for route := range fixtureSet {
		if _, ok := registered[route]; !ok {
			t.Errorf("route fixture %q has no production registration", route)
		}
	}
}

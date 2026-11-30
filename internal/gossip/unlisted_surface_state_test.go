package gossip_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func assertSurfaceFixtureSeeded(t *testing.T, fixture *unlistedSurfaceFixture) {
	t.Helper()
	if got, _ := fixture.store.QueryExactTopicAll("mesh:heartbeat", 0); len(got) != 1 {
		t.Fatalf("heartbeat setup count = %d, want 1", len(got))
	}
	ship, _ := fixture.directory.LookupSHIPByTopic("surface:overlay")
	slap, _ := fixture.directory.LookupSLAPByDomain(surfaceEndpoint)
	wantSHIP := 1
	if fixture.manager.Unlisted() {
		wantSHIP = 2
	}
	if len(ship) != wantSHIP || len(slap) != 1 {
		t.Fatalf("directory setup SHIP=%d SLAP=%d, want %d and 1", len(ship), len(slap), wantSHIP)
	}
	if len(fixture.manager.RecentConnections(20)) == 0 || len(fixture.manager.SlashWarnings()) == 0 || len(fixture.manager.PeerList()) == 0 {
		t.Fatal("connection, slash, or peer presence was not seeded")
	}
	if got := fixture.manager.PeerExchangeStatus().Candidates; got != 1 {
		t.Fatalf("peer-exchange setup count = %d, want 1", got)
	}
}

func assertRemotePresencePurged(t *testing.T, fixture *unlistedSurfaceFixture) {
	t.Helper()
	if got, _ := fixture.store.QueryExactTopicAll("mesh:heartbeat", 0); len(got) != 0 {
		t.Fatalf("heartbeat purge left %d records", len(got))
	}
	ship, _ := fixture.directory.LookupSHIPByTopic("surface:overlay")
	slap, _ := fixture.directory.LookupSLAPByDomain(surfaceEndpoint)
	if len(ship) != 0 || len(slap) != 0 {
		t.Fatalf("directory purge left SHIP=%d SLAP=%d", len(ship), len(slap))
	}
	if got := fixture.manager.PeerExchangeStatus().Candidates; got != 0 {
		t.Fatalf("peer-exchange purge left %d candidates", got)
	}
	if len(fixture.manager.PeerList()) != 0 || len(fixture.manager.RecentPublicConnections(20)) != 0 || len(fixture.manager.PublicSlashWarnings()) != 0 {
		t.Fatal("public peer, connection, or slash presence survived")
	}
	if got, _ := fixture.store.QueryPublicExactTopic(surfaceTopic, 10, 0); len(got) != 1 {
		t.Fatalf("relayed envelope count after purge = %d, want 1", len(got))
	}
	recorder := httptest.NewRecorder()
	fixture.server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/mesh/status", nil))
	if strings.Contains(recorder.Body.String(), "mesh:heartbeat") {
		t.Fatalf("warmed mesh/status topic cache survived purge: %s", recorder.Body.String())
	}
}

func assertLocalPresenceSurfaces(t *testing.T, fixture *unlistedSurfaceFixture) {
	t.Helper()
	ship, _ := fixture.directory.LookupSHIPByTopic("surface:overlay")
	selfRetained := false
	for _, entry := range ship {
		if strings.EqualFold(entry.IdentityPub, fixture.localIdentity) {
			selfRetained = true
		}
	}
	if !selfRetained {
		t.Fatal("local self-SHIP entry was removed from member sync storage")
	}
	for _, path := range []string{
		"/status", "/stats", "/mesh/status", "/mesh/nodes", "/overlay/lookup?topic=surface:overlay",
	} {
		recorder := httptest.NewRecorder()
		fixture.server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s status = %d: %s", path, recorder.Code, recorder.Body.String())
		}
		assertNoPresenceSentinels(t, path, recorder.Header(), recorder.Body.String(), fixture)
		if strings.HasPrefix(path, "/overlay/lookup") {
			body := strings.ToLower(recorder.Body.String())
			if strings.Contains(body, strings.ToLower(fixture.localIdentity)) || strings.Contains(body, strings.ToLower(localEndpoint)) {
				t.Fatalf("%s exposed local self-SHIP presence: %s", path, recorder.Body.String())
			}
		}
	}
}

func assertHeartbeatPresenceReads(t *testing.T, fixture *unlistedSurfaceFixture) {
	t.Helper()
	topicStatus := http.StatusNotFound
	if !fixture.manager.Unlisted() {
		topicStatus = http.StatusOK
	}
	for _, check := range []struct {
		path       string
		wantStatus int
	}{
		{"/data?topic=mesh:heartbeat", http.StatusOK},
		{"/topics", http.StatusOK},
		{"/topics/mesh:heartbeat", topicStatus},
		{"/.well-known/anvil", http.StatusOK},
	} {
		recorder := httptest.NewRecorder()
		fixture.server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, check.path, nil))
		if recorder.Code != check.wantStatus {
			t.Fatalf("%s status = %d, want %d: %s", check.path, recorder.Code, check.wantStatus, recorder.Body.String())
		}
		assertNoPresenceSentinels(t, check.path, recorder.Header(), recorder.Body.String(), fixture)
		if !fixture.manager.Unlisted() && (strings.HasPrefix(check.path, "/data?") || check.path == "/topics/mesh:heartbeat") {
			if !strings.Contains(recorder.Body.String(), fixture.visibleIdentity) || !strings.Contains(recorder.Body.String(), `"count":1`) {
				t.Fatalf("%s did not expose exactly the listed heartbeat: %s", check.path, recorder.Body.String())
			}
		}
		if fixture.manager.Unlisted() && strings.HasPrefix(check.path, "/data?") && !strings.Contains(recorder.Body.String(), `"count":0`) {
			t.Fatalf("%s did not suppress all local heartbeat presence: %s", check.path, recorder.Body.String())
		}
	}

	request := httptest.NewRequest(http.MethodGet, "/data/subscribe?topic=mesh:heartbeat", nil)
	ctx, cancel := context.WithCancel(request.Context())
	request = request.WithContext(ctx)
	recorder := newSurfaceStreamRecorder(true)
	done := make(chan struct{})
	go func() {
		fixture.server.Handler().ServeHTTP(recorder, request)
		close(done)
	}()
	select {
	case <-recorder.started:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for heartbeat SSE headers")
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	deadline := time.NewTimer(150 * time.Millisecond)
	for {
		fixture.server.NotifyEnvelope(fixture.heartbeat)
		select {
		case <-recorder.event:
			ticker.Stop()
			deadline.Stop()
			cancel()
			t.Fatal("public SSE emitted hidden heartbeat presence")
		case <-ticker.C:
			continue
		case <-deadline.C:
			ticker.Stop()
			cancel()
		}
		break
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat SSE handler did not stop")
	}
	assertNoPresenceSentinels(t, "/data/subscribe?topic=mesh:heartbeat", recorder.Header(), recorder.Body.String(), fixture)
}

func assertRelayedEnvelopeServed(t *testing.T, fixture *unlistedSurfaceFixture) {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/data?topic="+surfaceTopic, nil)
	fixture.server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), surfacePayload) || !strings.Contains(recorder.Body.String(), fixture.identity) {
		t.Fatalf("local-unlisted relayed envelope response = %d %s", recorder.Code, recorder.Body.String())
	}
}

func assertNoPresenceSentinels(t *testing.T, route string, header http.Header, body string, fixture *unlistedSurfaceFixture) {
	t.Helper()
	haystack := strings.ToLower(body)
	for key, values := range header {
		haystack += strings.ToLower(key + strings.Join(values, ""))
	}
	for _, alias := range fixture.aliases {
		if strings.Contains(haystack, strings.ToLower(alias)) {
			t.Fatalf("%s exposed identity alias %q: body=%s headers=%v", route, alias, body, header)
		}
	}
	for _, endpoint := range fixture.hiddenEndpoints {
		if strings.Contains(haystack, strings.ToLower(endpoint)) {
			t.Fatalf("%s exposed endpoint %q: body=%s headers=%v", route, endpoint, body, header)
		}
	}
}

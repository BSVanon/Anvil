package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func topologyKey(t *testing.T) (*ec.PrivateKey, string) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key, fmt.Sprintf("%x", key.PubKey().Compressed())
}

func signedTopologyEnvelope(t *testing.T, key *ec.PrivateKey, topic, payload string, timestamp int64) *envelope.Envelope {
	t.Helper()
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, TTL: 300, Timestamp: timestamp}
	env.Sign(key)
	return env
}

func topologyGET(t *testing.T, server *Server, path string) map[string]any {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, recorder.Code, recorder.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestPublicHeartbeatReadsUsePublicationAndProvenance(t *testing.T) {
	localKey, local := topologyKey(t)
	publicKey, published := topologyKey(t)
	privateKey, private := topologyKey(t)
	protectedKey, protected := topologyKey(t)
	manager := gossip.NewManager(gossip.ManagerConfig{IdentityKey: localKey, Classes: []gossip.PeerClass{
		{Name: "published", Peers: []string{published, protected}, ReceiveTopics: []string{"public:"}, Exposure: "public"},
		{Name: "private", Peers: []string{private}, ReceiveTopics: []string{"private:"}, Exposure: "private"},
	}})
	server := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.GossipMgr = manager
		cfg.IdentityPub = local
	})
	now := time.Now().Unix()
	fixtures := []struct {
		env    *envelope.Envelope
		origin envelope.Origin
	}{
		{signedTopologyEnvelope(t, publicKey, heartbeatTopic, `{"node":"published"}`, now), envelope.OpenOrigin()},
		{signedTopologyEnvelope(t, privateKey, heartbeatTopic, `{"node":"private"}`, now+1), envelope.ClassOrigin(1, false)},
		{signedTopologyEnvelope(t, protectedKey, heartbeatTopic, `{"node":"protected"}`, now+2), envelope.MemberOrigin()},
		{signedTopologyEnvelope(t, localKey, heartbeatTopic, `{"node":"self"}`, now+3), envelope.LocalOrigin()},
	}
	for _, fixture := range fixtures {
		if err := server.envelopeStore.IngestFrom(fixture.env, fixture.origin); err != nil {
			t.Fatal(err)
		}
	}
	app := signedTopologyEnvelope(t, privateKey, "app:still-public", `{"value":"app-boundary"}`, now+4)
	if err := server.envelopeStore.IngestFrom(app, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}

	data := topologyGET(t, server, "/data?topic=mesh:heartbeat")
	encoded, _ := json.Marshal(data)
	if data["count"] != float64(2) || strings.Contains(string(encoded), private) || strings.Contains(string(encoded), protected) {
		t.Fatalf("public heartbeat data = %s, want self and published only", encoded)
	}
	if !strings.Contains(string(encoded), published) || !strings.Contains(string(encoded), local) {
		t.Fatalf("public heartbeat data omitted self or published signer: %s", encoded)
	}
	topics := topologyGET(t, server, "/topics")
	topic := topologyGET(t, server, "/topics/mesh:heartbeat")
	for path, body := range map[string]map[string]any{"/topics": topics, "/topics/mesh:heartbeat": topic} {
		bodyJSON, _ := json.Marshal(body)
		if strings.Contains(string(bodyJSON), private) || strings.Contains(string(bodyJSON), protected) || !strings.Contains(string(bodyJSON), `"count":2`) {
			t.Errorf("%s heartbeat projection = %s", path, bodyJSON)
		}
	}
	appData := topologyGET(t, server, "/data?topic=app:still-public")
	appJSON, _ := json.Marshal(appData)
	if appData["count"] != float64(1) || !strings.Contains(string(appJSON), "app-boundary") {
		t.Fatalf("app-envelope public read boundary changed: %s", appJSON)
	}
	for _, fixture := range fixtures {
		want := fixture.env.Pubkey == published || fixture.env.Pubkey == local
		if got := server.envelopeVisibleToSubscriber(fixture.env, false); got != want {
			t.Errorf("SSE heartbeat signer %s visible = %t, want %t", fixture.env.Pubkey, got, want)
		}
	}

	subscribed := make(chan struct{})
	server.sseHub.onSubscribe = func(topic string) {
		if topic == heartbeatTopic {
			close(subscribed)
		}
	}
	stream := &heartbeatStreamResponse{streamTestResponse: newStreamTestResponse(), events: make(chan struct{}, 2)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		server.Handler().ServeHTTP(stream, httptest.NewRequest(http.MethodGet, "/data/subscribe?topic=mesh:heartbeat", nil).WithContext(ctx))
		close(done)
	}()
	select {
	case <-subscribed:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("heartbeat SSE route did not subscribe")
	}
	for _, fixture := range fixtures {
		server.NotifyEnvelope(fixture.env)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-stream.events:
		case <-time.After(time.Second):
			cancel()
			t.Fatal("heartbeat SSE route omitted a visible self/published event")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("heartbeat SSE route did not stop")
	}
	_, streamBody := stream.result()
	if strings.Contains(streamBody, private) || strings.Contains(streamBody, protected) || !strings.Contains(streamBody, published) || !strings.Contains(streamBody, local) {
		t.Fatalf("heartbeat SSE projection = %s", streamBody)
	}
}

type heartbeatStreamResponse struct {
	*streamTestResponse
	events chan struct{}
}

func (w *heartbeatStreamResponse) Write(p []byte) (int, error) {
	n, err := w.streamTestResponse.Write(p)
	if bytes.Contains(p, []byte("data:")) {
		w.events <- struct{}{}
	}
	return n, err
}

func TestPublicSHIPRoutesAndCountsUseOneProjection(t *testing.T) {
	_, published := topologyKey(t)
	_, private := topologyKey(t)
	_, protected := topologyKey(t)
	directory, err := overlay.NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	manager := gossip.NewManager(gossip.ManagerConfig{Classes: []gossip.PeerClass{
		{Name: "published", Peers: []string{published, protected}, ReceiveTopics: []string{"public:"}, Exposure: "public"},
		{Name: "private", Peers: []string{private}, ReceiveTopics: []string{"private:"}, Exposure: "private"},
	}})
	server := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.GossipMgr, cfg.OverlayDir = manager, directory })
	for _, fixture := range []struct {
		identity string
		origin   envelope.Origin
	}{
		{published, envelope.OpenOrigin()},
		{private, envelope.ClassOrigin(2, false)},
		{protected, envelope.MemberOrigin()},
	} {
		if err := directory.AddSHIPPeerFromGossipOrigin(fixture.identity, fixture.identity[:12]+".invalid", "node", "1", "topic", fixture.origin); err != nil {
			t.Fatal(err)
		}
	}
	lookup := topologyGET(t, server, "/overlay/lookup?topic=topic")
	lookupJSON, _ := json.Marshal(lookup)
	if lookup["count"] != float64(1) || !strings.Contains(string(lookupJSON), published) || strings.Contains(string(lookupJSON), private) || strings.Contains(string(lookupJSON), protected) {
		t.Fatalf("public overlay lookup = %s", lookupJSON)
	}
	meshNodesJSON, _ := json.Marshal(topologyGET(t, server, "/mesh/nodes"))
	if !strings.Contains(string(meshNodesJSON), published) || strings.Contains(string(meshNodesJSON), private) || strings.Contains(string(meshNodesJSON), protected) {
		t.Fatalf("public mesh nodes SHIP projection = %s", meshNodesJSON)
	}
	for _, path := range []string{"/mesh/status", "/stats", "/.well-known/anvil"} {
		body := topologyGET(t, server, path)
		bodyJSON, _ := json.Marshal(body)
		if !strings.Contains(string(bodyJSON), `"ship_count":1`) && !strings.Contains(string(bodyJSON), `"known_nodes":1`) {
			t.Errorf("GET %s did not use public SHIP count: %s", path, bodyJSON)
		}
	}

	closed := gossip.NewManager(gossip.ManagerConfig{AllowedPeers: []string{published}})
	closedServer := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.GossipMgr, cfg.OverlayDir = closed, directory })
	for _, path := range []string{"/overlay/lookup?topic=topic", "/mesh/status", "/stats", "/.well-known/anvil"} {
		bodyJSON, _ := json.Marshal(topologyGET(t, closedServer, path))
		if strings.Contains(string(bodyJSON), `"ship_count":1`) || strings.Contains(string(bodyJSON), `"known_nodes":1`) || strings.Contains(string(bodyJSON), published) {
			t.Errorf("closed GET %s exposed SHIP topology: %s", path, bodyJSON)
		}
	}
}

func TestPublicZeroPeerWarningDescribesPublishedPeers(t *testing.T) {
	open := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.GossipMgr = gossip.NewManager(gossip.ManagerConfig{}) })
	for _, path := range []string{"/status", "/stats"} {
		body, _ := json.Marshal(topologyGET(t, open, path))
		if !strings.Contains(string(body), "mesh has zero published peers") || strings.Contains(string(body), "zero connected peers") {
			t.Errorf("open GET %s warning = %s", path, body)
		}
	}
	_, member := topologyKey(t)
	closed := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.GossipMgr = gossip.NewManager(gossip.ManagerConfig{AllowedPeers: []string{member}})
	})
	for _, path := range []string{"/status", "/stats"} {
		body, _ := json.Marshal(topologyGET(t, closed, path))
		if strings.Contains(string(body), "mesh has zero") {
			t.Errorf("closed GET %s emitted mesh-count warning: %s", path, body)
		}
	}
}

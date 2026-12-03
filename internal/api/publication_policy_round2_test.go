package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/overlay"
)

func TestNilManagerRestartUsesConfiguredPublicationPolicy(t *testing.T) {
	memberKey, memberIdentity := topologyKey(t)
	_, protectedSHIPIdentity := topologyKey(t)
	_, legacyIdentity := topologyKey(t)
	envelopePath, overlayPath := t.TempDir(), t.TempDir()
	store, err := envelope.NewStore(envelopePath, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	directory, err := overlay.NewDirectory(overlayPath)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	protected := &envelope.Envelope{
		Type: "data", Topic: heartbeatTopic, Payload: `{"node":"protected-restart"}`,
		Durable: true, Timestamp: time.Now().Unix(),
		Monetization: &envelope.Monetization{Model: envelope.MonetizationFree},
	}
	protected.Sign(memberKey)
	if err := store.IngestFrom(protected, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	if err := directory.AddSHIPPeerFromGossipOrigin(memberIdentity, "policy-protected.invalid", "policy-protected", "1", "restart:topic", envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	if err := directory.AddSHIPPeerFromGossipOrigin(protectedSHIPIdentity, "origin-protected.invalid", "origin-protected", "1", "restart:topic", envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	if err := directory.AddSHIPPeerFromGossip(legacyIdentity, "legacy.invalid", "legacy-restart", "1", "restart:topic"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := directory.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = envelope.NewStore(envelopePath, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	directory, err = overlay.NewDirectory(overlayPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })

	policies := map[string]gossip.PublicationPolicyConfig{
		"closed":   {AllowedPeers: []string{memberIdentity}},
		"unlisted": {Unlisted: true},
		"private_class": {Classes: []gossip.PeerClass{{
			Name: "private", Peers: []string{memberIdentity}, Exposure: "private",
		}}},
	}
	for name, policyConfig := range policies {
		t.Run(name, func(t *testing.T) {
			server := testServerWithConfig(t, func(cfg *ServerConfig) {
				cfg.EnvelopeStore = store
				cfg.OverlayDir = directory
				cfg.GossipMgr = nil
				cfg.PublicationPolicy = gossip.NewPublicationPolicy(policyConfig)
			})
			for _, path := range []string{
				"/data?topic=mesh:heartbeat", "/topics", "/topics/mesh:heartbeat",
				"/mesh/nodes", "/mesh/status", "/stats", "/status",
				"/.well-known/anvil", "/overlay/lookup?topic=restart:topic",
			} {
				recorder := httptest.NewRecorder()
				server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
				wantStatus := http.StatusOK
				if path == "/topics/mesh:heartbeat" {
					wantStatus = http.StatusNotFound
				}
				if recorder.Code != wantStatus {
					t.Fatalf("GET %s = %d, want %d: %s", path, recorder.Code, wantStatus, recorder.Body.String())
				}
				body := recorder.Body.String()
				for _, secret := range []string{
					memberIdentity, protectedSHIPIdentity, legacyIdentity, "protected-restart",
					"policy-protected", "origin-protected", "legacy-restart", "legacy.invalid",
				} {
					if strings.Contains(body, secret) {
						t.Errorf("GET %s exposed %q: %s", path, secret, body)
					}
				}
			}
			resolver := newTopicMonetizationResolver(store, server.publicationPolicy)
			if got := resolver.Resolve(heartbeatTopic); got != nil {
				t.Fatalf("heartbeat payment resolver exposed protected metadata: %+v", got)
			}
			assertHiddenHeartbeatSSE(t, server, protected)
		})
	}
}

func assertHiddenHeartbeatSSE(t *testing.T, server *Server, hidden *envelope.Envelope) {
	t.Helper()
	subscribed := make(chan struct{})
	server.sseHub.onSubscribe = func(topic string) {
		if topic == heartbeatTopic {
			close(subscribed)
		}
	}
	stream := &heartbeatStreamResponse{streamTestResponse: newStreamTestResponse(), events: make(chan struct{}, 1)}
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
	server.NotifyEnvelope(hidden)
	select {
	case <-stream.events:
		cancel()
		t.Fatal("heartbeat SSE route exposed a protected restart record")
	case <-time.After(25 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("heartbeat SSE route did not stop")
	}
}

func TestV380SHIPRecordsRemainPublicAfterOpenNodeUpgrade(t *testing.T) {
	_, identity := topologyKey(t)
	path := t.TempDir()
	directory, err := overlay.NewDirectory(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := directory.AddSHIPPeerFromGossip(identity, "legacy.example", "legacy-node", "3.8.0", "legacy:topic"); err != nil {
		t.Fatal(err)
	}
	if err := directory.Close(); err != nil {
		t.Fatal(err)
	}
	directory, err = overlay.NewDirectory(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	if origin := directory.SHIPPublicationOrigin(identity, "legacy.example", "legacy:topic"); origin.Retained {
		t.Fatalf("v3.8.0-shaped SHIP origin = %+v, want unretained", origin)
	}
	if floor := directory.SHIPFloor(identity, "legacy.example", "legacy:topic"); floor != envelope.EgressMembersOnly {
		t.Fatalf("wire SHIP floor = %d, want fail-closed members-only", floor)
	}
	server := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.OverlayDir = directory
		cfg.GossipMgr = nil
		cfg.PublicationPolicy = gossip.NewPublicationPolicy(gossip.PublicationPolicyConfig{})
	})
	for _, route := range []string{"/mesh/nodes", "/overlay/lookup?topic=legacy:topic"} {
		body, err := json.Marshal(topologyGET(t, server, route))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), identity) || !strings.Contains(string(body), "legacy-node") {
			t.Errorf("GET %s lost v3.8.0 SHIP record: %s", route, body)
		}
	}
}

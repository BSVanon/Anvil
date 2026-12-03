package gossip_test

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/operatorview"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

var publicTopologyPaths = []string{
	"/mesh/nodes",
	"/mesh/status",
	"/status",
	"/stats",
	"/.well-known/anvil",
}

func TestPublicTopologyRoutesUsePublishedPeerProjection(t *testing.T) {
	publicKey, _ := ec.NewPrivateKey()
	ordinaryKey, _ := ec.NewPrivateKey()
	privateKey, _ := ec.NewPrivateKey()
	unlistedKey, _ := ec.NewPrivateKey()
	publicIdentity := fmt.Sprintf("%x", publicKey.PubKey().Compressed())
	ordinaryIdentity := fmt.Sprintf("%x", ordinaryKey.PubKey().Compressed())
	privateIdentity := fmt.Sprintf("%x", privateKey.PubKey().Compressed())
	unlistedIdentity := fmt.Sprintf("%x", unlistedKey.PubKey().Compressed())
	connectionLog, err := gossip.NewConnectionLog(t.TempDir()+"/connections.jsonl", 20)
	if err != nil {
		t.Fatal(err)
	}

	manager := gossip.NewManager(gossip.ManagerConfig{
		ConnectionLog: connectionLog,
		Classes: []gossip.PeerClass{
			{Name: "published", Peers: []string{publicIdentity, unlistedIdentity}, ReceiveTopics: []string{"public:"}, Exposure: "public"},
			{Name: "restricted", Peers: []string{privateIdentity}, ReceiveTopics: []string{"private:"}, Exposure: "private"},
		},
	})
	gossip.ExportUnlistedTestAddPeer(manager, publicIdentity, publicKey.PubKey(), "wss://public.invalid/mesh")
	gossip.ExportUnlistedTestAddPeer(manager, ordinaryIdentity, ordinaryKey.PubKey(), "wss://ordinary.invalid/mesh")
	gossip.ExportUnlistedTestAddPeer(manager, privateIdentity, privateKey.PubKey(), "wss://private.invalid/mesh")
	gossip.ExportUnlistedTestAddPeer(manager, unlistedIdentity, unlistedKey.PubKey(), "wss://unlisted.invalid/mesh")
	gossip.ExportUnlistedTestSetPeer(manager, unlistedIdentity, true)
	for _, identity := range []string{publicIdentity, ordinaryIdentity, privateIdentity, unlistedIdentity} {
		connectionLog.Record(gossip.ConnectionEvent{Event: "identified", Identity: identity, PeerCount: 4})
	}

	server := newTopologyServer(t, manager)
	for _, path := range publicTopologyPaths {
		t.Run(path, func(t *testing.T) {
			body := requestTopologyJSON(t, server, path, "")
			assertPublicTopology(t, path, body, 2, []string{publicIdentity, ordinaryIdentity}, privateIdentity, unlistedIdentity)
		})
	}

	admin := requestTopologyJSON(t, server, "/admin/node", "test-token")
	peers := peerIdentities(t, admin["peers"])
	for _, identity := range []string{publicIdentity, ordinaryIdentity, privateIdentity, unlistedIdentity} {
		if !peers[identity] {
			t.Errorf("operator peer list omitted %s: %#v", identity, admin["peers"])
		}
	}
}

func TestClosedNodePublishesNoPeerTopology(t *testing.T) {
	memberKey, _ := ec.NewPrivateKey()
	memberIdentity := fmt.Sprintf("%x", memberKey.PubKey().Compressed())
	connectionLog, err := gossip.NewConnectionLog(t.TempDir()+"/connections.jsonl", 20)
	if err != nil {
		t.Fatal(err)
	}
	manager := gossip.NewManager(gossip.ManagerConfig{AllowedPeers: []string{memberIdentity}, ConnectionLog: connectionLog})
	gossip.ExportUnlistedTestAddPeer(manager, memberIdentity, memberKey.PubKey(), "wss://member.invalid/mesh")
	connectionLog.Record(gossip.ConnectionEvent{Event: "identified", Identity: memberIdentity, PeerCount: 1})

	server := newTopologyServer(t, manager)
	for _, path := range publicTopologyPaths {
		t.Run(path, func(t *testing.T) {
			body := requestTopologyJSON(t, server, path, "")
			assertPublicTopology(t, path, body, 0, nil, memberIdentity)
		})
	}

	admin := requestTopologyJSON(t, server, "/admin/node", "test-token")
	if peers := peerIdentities(t, admin["peers"]); !peers[memberIdentity] {
		t.Fatalf("operator peer list omitted closed member: %#v", admin["peers"])
	}
}

func TestPublicTopologyAggregateRoutesUsePublishedRecords(t *testing.T) {
	publicKey, _ := ec.NewPrivateKey()
	privateKey, _ := ec.NewPrivateKey()
	targetKey, _ := ec.NewPrivateKey()
	publicIdentity := fmt.Sprintf("%x", publicKey.PubKey().Compressed())
	privateIdentity := fmt.Sprintf("%x", privateKey.PubKey().Compressed())
	targetIdentity := fmt.Sprintf("%x", targetKey.PubKey().Compressed())
	manager := gossip.NewManager(gossip.ManagerConfig{PeerExchange: true, Classes: []gossip.PeerClass{
		{Name: "published", Peers: []string{publicIdentity, targetIdentity}, ReceiveTopics: []string{"public:"}, Exposure: "public"},
		{Name: "private", Peers: []string{privateIdentity}, ReceiveTopics: []string{"private:"}, Exposure: "private"},
	}})
	now := time.Now().Unix()
	for i, key := range []*ec.PrivateKey{publicKey, privateKey} {
		env := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: fmt.Sprintf(`{"mesh_url":"wss://peer-%d.invalid/mesh"}`, i), TTL: 300, Timestamp: now + int64(i)}
		env.Sign(key)
		gossip.ExportUnlistedTestObserveAdvert(manager, env)
	}
	gossip.ExportUnlistedTestAddSlash(manager, gossip.SlashWarningPayload{Target: targetIdentity, Reporter: publicIdentity, Reason: gossip.SlashBadProof, Timestamp: now})
	gossip.ExportUnlistedTestAddSlash(manager, gossip.SlashWarningPayload{Target: targetIdentity, Reporter: privateIdentity, Reason: gossip.SlashBadProof, Timestamp: now})
	directory, err := overlay.NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	if err := directory.AddSHIPPeerFromGossipOrigin(publicIdentity, "public.invalid", "public", "1", "topic", envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	if err := directory.AddSHIPPeerFromGossipOrigin(privateIdentity, "private.invalid", "private", "1", "topic", envelope.ClassOrigin(1, false)); err != nil {
		t.Fatal(err)
	}
	server := newTopologyServer(t, manager, directory)
	mesh := requestTopologyJSON(t, server, "/mesh/status", "")
	if candidates := mesh["peer_exchange"].(map[string]any)["candidates"]; candidates != float64(1) {
		t.Fatalf("public PEX candidates = %#v, want 1", candidates)
	}
	stats := requestTopologyJSON(t, server, "/stats", "")
	statsJSON, _ := json.Marshal(stats)
	if strings.Contains(string(statsJSON), privateIdentity) || !strings.Contains(string(statsJSON), publicIdentity) {
		t.Fatalf("public stats slash/SHIP projection = %s", statsJSON)
	}
	for _, path := range []string{"/overlay/lookup?topic=topic", "/.well-known/anvil"} {
		body, _ := json.Marshal(requestTopologyJSON(t, server, path, ""))
		if strings.Contains(string(body), privateIdentity) || strings.Contains(string(body), "private.invalid") {
			t.Errorf("GET %s exposed private topology: %s", path, body)
		}
	}

	closed := gossip.NewManager(gossip.ManagerConfig{AllowedPeers: []string{publicIdentity}, PeerExchange: true})
	closedHeartbeat := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: `{"mesh_url":"wss://closed.invalid/mesh"}`, TTL: 300, Timestamp: now}
	closedHeartbeat.Sign(publicKey)
	gossip.ExportUnlistedTestObserveAdvert(closed, closedHeartbeat)
	gossip.ExportUnlistedTestAddSlash(closed, gossip.SlashWarningPayload{Target: targetIdentity, Reporter: publicIdentity, Reason: gossip.SlashBadProof, Timestamp: now})
	closedServer := newTopologyServer(t, closed, directory)
	for _, path := range []string{"/mesh/status", "/stats", "/overlay/lookup?topic=topic", "/.well-known/anvil"} {
		body, _ := json.Marshal(requestTopologyJSON(t, closedServer, path, ""))
		if strings.Contains(string(body), publicIdentity) || strings.Contains(string(body), targetIdentity) || strings.Contains(string(body), `"candidates":1`) || strings.Contains(string(body), `"ship_count":1`) || strings.Contains(string(body), `"known_nodes":1`) {
			t.Errorf("closed GET %s exposed aggregate topology: %s", path, body)
		}
	}
}

func TestAdminNodeAndInfoTopologyParity(t *testing.T) {
	publicKey, _ := ec.NewPrivateKey()
	privateKey, _ := ec.NewPrivateKey()
	unlistedKey, _ := ec.NewPrivateKey()
	memberKey, _ := ec.NewPrivateKey()
	publicIdentity := fmt.Sprintf("%x", publicKey.PubKey().Compressed())
	privateIdentity := fmt.Sprintf("%x", privateKey.PubKey().Compressed())
	unlistedIdentity := fmt.Sprintf("%x", unlistedKey.PubKey().Compressed())
	memberIdentity := fmt.Sprintf("%x", memberKey.PubKey().Compressed())
	connectionLog, err := gossip.NewConnectionLog(t.TempDir()+"/connections.jsonl", 20)
	if err != nil {
		t.Fatal(err)
	}
	manager := gossip.NewManager(gossip.ManagerConfig{
		AllowedPeers: []string{memberIdentity}, ConnectionLog: connectionLog,
		Classes: []gossip.PeerClass{
			{Name: "published", Peers: []string{publicIdentity, unlistedIdentity}, ReceiveTopics: []string{"public:"}, Exposure: "public"},
			{Name: "private", Peers: []string{privateIdentity}, ReceiveTopics: []string{"private:"}, Exposure: "private"},
		},
	})
	for identity, fixture := range map[string]struct {
		key      *ec.PrivateKey
		endpoint string
	}{
		publicIdentity:   {publicKey, "wss://public.invalid/mesh"},
		privateIdentity:  {privateKey, "wss://private.invalid/mesh"},
		unlistedIdentity: {unlistedKey, "wss://unlisted.invalid/mesh"},
		memberIdentity:   {memberKey, "wss://member.invalid/mesh"},
	} {
		gossip.ExportUnlistedTestAddPeer(manager, identity, fixture.key.PubKey(), fixture.endpoint)
	}
	gossip.ExportUnlistedTestSetPeer(manager, unlistedIdentity, true)
	connectionLog.Record(gossip.ConnectionEvent{Event: "identified", Identity: memberIdentity, Endpoint: "wss://member.invalid/mesh"})
	server := newTopologyServer(t, manager)
	admin := requestTopologyJSON(t, server, "/admin/node", "test-token")
	encoded, err := json.Marshal(admin)
	if err != nil {
		t.Fatal(err)
	}
	var topology operatorview.Topology
	if err := json.Unmarshal(encoded, &topology); err != nil {
		t.Fatal(err)
	}
	if len(topology.Peers) != 4 {
		t.Fatalf("CLI topology decoded %d admin peers, want 4", len(topology.Peers))
	}
	cliJSON := make(map[string]any)
	topology.AddJSON(cliJSON)
	adminPeers, _ := json.Marshal(admin["peers"])
	cliPeers, _ := json.Marshal(cliJSON["peers"])
	var adminPeerValue, cliPeerValue any
	_ = json.Unmarshal(adminPeers, &adminPeerValue)
	_ = json.Unmarshal(cliPeers, &cliPeerValue)
	if !reflect.DeepEqual(adminPeerValue, cliPeerValue) {
		t.Fatalf("admin/CLI peer snapshots differ:\nadmin %s\nCLI   %s", adminPeers, cliPeers)
	}
	adminRecent, _ := json.Marshal(admin["recent_connections"])
	cliRecent, _ := json.Marshal(cliJSON["recent_connections"])
	var adminRecentValue, cliRecentValue any
	_ = json.Unmarshal(adminRecent, &adminRecentValue)
	_ = json.Unmarshal(cliRecent, &cliRecentValue)
	if !reflect.DeepEqual(adminRecentValue, cliRecentValue) {
		t.Fatalf("admin/CLI connection snapshots differ:\nadmin %s\nCLI   %s", adminRecent, cliRecent)
	}
	var text strings.Builder
	topology.WriteText(&text)
	for _, identity := range []string{publicIdentity, privateIdentity, unlistedIdentity, memberIdentity} {
		if !strings.Contains(text.String(), identity) {
			t.Errorf("CLI text omitted admin peer %s: %s", identity, text.String())
		}
	}
}

func newTopologyServer(t *testing.T, manager *gossip.Manager, directories ...*overlay.Directory) *api.Server {
	t.Helper()
	headerStore, err := headers.NewTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	proofStore, err := spv.NewProofStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proofStore.Close() })
	envelopeStore, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envelopeStore.Close() })
	localKey, _ := ec.NewPrivateKey()
	var directory *overlay.Directory
	if len(directories) > 0 {
		directory = directories[0]
	}
	return api.NewServer(api.ServerConfig{
		HeaderStore: headerStore, ProofStore: proofStore, EnvelopeStore: envelopeStore,
		OverlayDir:  directory,
		Validator:   spv.NewValidator(headerStore),
		Broadcaster: txrelay.NewBroadcaster(txrelay.NewMempool(), nil, slog.Default()),
		GossipMgr:   manager, AuthToken: "test-token", NodeName: "node",
		IdentityPub: fmt.Sprintf("%x", localKey.PubKey().Compressed()),
	})
}

func requestTopologyJSON(t *testing.T, server *api.Server, path, token string) map[string]any {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode GET %s: %v", path, err)
	}
	return body
}

func assertPublicTopology(t *testing.T, path string, body map[string]any, wantCount int, published []string, hidden ...string) {
	t.Helper()
	var peerCount any
	var listed map[string]bool
	switch path {
	case "/mesh/nodes":
		nodes, ok := body["nodes"].([]any)
		if !ok {
			peerCount = body["count"]
			break
		}
		listed = nodeIdentities(t, nodes)
		for _, raw := range nodes {
			node := raw.(map[string]any)
			evidence, _ := node["evidence"].(map[string]any)
			if evidence["self"] == true {
				peerCount = node["peers"]
			}
		}
	case "/.well-known/anvil":
		mesh := body["mesh"].(map[string]any)
		peerCount = mesh["peers"]
	default:
		mesh := body["mesh"].(map[string]any)
		peerCount = mesh["peers"]
		if raw, exists := mesh["peer_list"]; exists {
			listed = peerIdentities(t, raw)
		}
	}
	if peerCount != float64(wantCount) {
		t.Errorf("GET %s peer count = %#v, want %d; body=%#v", path, peerCount, wantCount, body)
	}
	for _, identity := range published {
		if listed != nil && !listed[identity] {
			t.Errorf("GET %s omitted published peer %s: %#v", path, identity, body)
		}
	}
	for _, identity := range hidden {
		if listed[identity] {
			t.Errorf("GET %s exposed unpublished peer %s: %#v", path, identity, body)
		}
		encoded, _ := json.Marshal(body)
		if strings.Contains(string(encoded), identity) {
			t.Errorf("GET %s named unpublished peer %s outside its peer list: %#v", path, identity, body)
		}
	}
}

func nodeIdentities(t *testing.T, nodes []any) map[string]bool {
	t.Helper()
	identities := make(map[string]bool, len(nodes))
	for _, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("node = %#v", raw)
		}
		identity, _ := node["identity"].(string)
		identities[identity] = true
	}
	return identities
}

func peerIdentities(t *testing.T, raw any) map[string]bool {
	t.Helper()
	peers, ok := raw.([]any)
	if !ok {
		t.Fatalf("peer list = %#v", raw)
	}
	identities := make(map[string]bool, len(peers))
	for _, entry := range peers {
		peer, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("peer = %#v", entry)
		}
		identity, _ := peer["identity"].(string)
		identities[identity] = true
	}
	return identities
}

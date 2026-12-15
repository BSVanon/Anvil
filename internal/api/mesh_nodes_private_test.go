package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestMeshPrivateCensusDeduplicatesAcceptedHeartbeats(t *testing.T) {
	publicA, _ := ec.PrivateKeyFromBytes([]byte{21})
	publicB, _ := ec.PrivateKeyFromBytes([]byte{22})
	private, _ := ec.PrivateKeyFromBytes([]byte{23})
	privateID := fmt.Sprintf("%x", private.PubKey().Compressed())
	manager := gossip.NewManager(gossip.ManagerConfig{Classes: []gossip.PeerClass{{
		Name: "private", Peers: []string{privateID}, ReceiveTopics: []string{""}, Exposure: "private",
	}}})
	t.Cleanup(manager.Stop)
	server := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.GossipMgr = manager
		cfg.IdentityPub = strings.Repeat("0", 66)
	})
	shared := "0123456789abcdef0123456789abcdef"
	other := "abcdefabcdefabcdefabcdefabcdefab"
	addHeartbeat := func(key *ec.PrivateKey, peers []string, timestamp int64) {
		payload, _ := json.Marshal(map[string]any{"node": "reporter", "private_peers": peers})
		env := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: string(payload), TTL: 300, Timestamp: timestamp}
		env.Sign(key)
		server.envelopeStore.StoreEphemeralDirect(env)
	}
	addHeartbeat(publicA, []string{shared, strings.ToUpper(other), "not-hex"}, time.Now().Unix())
	addHeartbeat(publicB, []string{shared}, time.Now().Unix()+1)
	addHeartbeat(private, []string{other}, time.Now().Unix()+2)

	response := meshNodesResponse(t, server)
	if response.PrivateCount != 1 || len(response.PrivateNodes) != 1 || response.PrivateNodes[0].Tag != shared {
		t.Fatalf("private census = count %d nodes %+v", response.PrivateCount, response.PrivateNodes)
	}
	wantLinked := []string{
		fmt.Sprintf("%x", publicA.PubKey().Compressed()),
		fmt.Sprintf("%x", publicB.PubKey().Compressed()),
	}
	sort.Strings(wantLinked)
	if fmt.Sprint(response.PrivateNodes[0].Linked) != fmt.Sprint(wantLinked) {
		t.Fatalf("linked = %v, want %v", response.PrivateNodes[0].Linked, wantLinked)
	}
}

func TestMeshPrivateCensusCapPreservesUncappedCount(t *testing.T) {
	manager := gossip.NewManager(gossip.ManagerConfig{})
	t.Cleanup(manager.Stop)
	server := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.GossipMgr = manager })
	nextTag := 0
	for reporter := 0; reporter < 5; reporter++ {
		key, _ := ec.PrivateKeyFromBytes([]byte{byte(40 + reporter)})
		tags := make([]string, 0, 128)
		for len(tags) < 128 && nextTag < maxMeshPrivateNodes+1 {
			tags = append(tags, fmt.Sprintf("%032x", nextTag))
			nextTag++
		}
		payload, _ := json.Marshal(map[string]any{"node": "reporter", "private_peers": tags})
		env := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: string(payload), TTL: 300, Timestamp: time.Now().Unix() + int64(reporter)}
		env.Sign(key)
		server.envelopeStore.StoreEphemeralDirect(env)
	}
	response := meshNodesResponse(t, server)
	if response.PrivateCount != maxMeshPrivateNodes+1 || len(response.PrivateNodes) != maxMeshPrivateNodes {
		t.Fatalf("private cap = count %d length %d", response.PrivateCount, len(response.PrivateNodes))
	}
	if response.PrivateNodes[0].Tag != fmt.Sprintf("%032x", 0) {
		t.Fatalf("private nodes are not sorted: first=%+v", response.PrivateNodes[0])
	}
}

func TestMeshPrivateCensusCapsEachHeartbeatDeterministically(t *testing.T) {
	census := &meshPrivateCensus{publish: true, linked: make(map[string]map[string]struct{})}
	tags := make([]string, 0, maxPrivateTagsPerHeartbeat+3)
	for i := maxPrivateTagsPerHeartbeat + 1; i >= 0; i-- {
		tags = append(tags, fmt.Sprintf("%032x", i))
	}
	tags = append(tags, "not-a-tag")
	census.addHeartbeat("reporter", tags)

	response := make(map[string]any)
	census.addResponse(response)
	nodes := response["private_nodes"].([]MeshPrivateNode)
	if response["private_count"] != maxPrivateTagsPerHeartbeat || len(nodes) != maxPrivateTagsPerHeartbeat {
		t.Fatalf("heartbeat cap = count %v length %d", response["private_count"], len(nodes))
	}
	if nodes[0].Tag != fmt.Sprintf("%032x", 0) || nodes[len(nodes)-1].Tag != fmt.Sprintf("%032x", maxPrivateTagsPerHeartbeat-1) {
		t.Fatalf("heartbeat cap kept non-deterministic tags: first=%s last=%s", nodes[0].Tag, nodes[len(nodes)-1].Tag)
	}
}

func TestMeshPrivateCensusCapsLinkedIdentities(t *testing.T) {
	census := &meshPrivateCensus{publish: true, linked: make(map[string]map[string]struct{})}
	const tag = "0123456789abcdef0123456789abcdef"
	for i := maxPrivateNodeLinks + 7; i >= 0; i-- {
		census.addHeartbeat(fmt.Sprintf("identity-%02d", i), []string{tag})
	}

	response := make(map[string]any)
	census.addResponse(response)
	nodes := response["private_nodes"].([]MeshPrivateNode)
	if response["private_count"] != 1 || len(nodes) != 1 || len(nodes[0].Linked) != maxPrivateNodeLinks {
		t.Fatalf("linked cap = count %v nodes %+v", response["private_count"], nodes)
	}
	if nodes[0].Linked[0] != "identity-00" || nodes[0].Linked[len(nodes[0].Linked)-1] != "identity-31" {
		t.Fatalf("linked cap kept non-deterministic identities: %v", nodes[0].Linked)
	}
}

func TestHiddenMeshNodesResponseOmitsPrivateCensusFields(t *testing.T) {
	for _, test := range []struct {
		name string
		cfg  gossip.ManagerConfig
	}{
		{"unlisted", gossip.ManagerConfig{Unlisted: true}},
		{"closed", gossip.ManagerConfig{AllowedPeers: []string{"member"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := gossip.NewManager(test.cfg)
			t.Cleanup(manager.Stop)
			server := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.GossipMgr = manager })
			recorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/mesh/nodes", nil))
			var body map[string]any
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body["count"] != float64(0) {
				t.Fatalf("hidden count = %v", body["count"])
			}
			if _, ok := body["private_count"]; ok {
				t.Fatalf("hidden response exposed private_count: %s", recorder.Body.String())
			}
			if _, ok := body["private_nodes"]; ok {
				t.Fatalf("hidden response exposed private_nodes: %s", recorder.Body.String())
			}
		})
	}
}

type meshPrivateResponse struct {
	PrivateCount int               `json:"private_count"`
	PrivateNodes []MeshPrivateNode `json:"private_nodes"`
	Nodes        []MeshNode        `json:"nodes"`
}

func meshNodesResponse(t *testing.T, server *Server) meshPrivateResponse {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/mesh/nodes", nil))
	var response meshPrivateResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response
}

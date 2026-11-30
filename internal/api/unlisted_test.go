package api

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/gossip"
)

func TestUnlistedPublicRoutesReturnCountsWithoutPeerLists(t *testing.T) {
	server := testServer(t)
	connectionLog, err := gossip.NewConnectionLog(t.TempDir()+"/connections.jsonl", 10)
	if err != nil {
		t.Fatal(err)
	}
	connectionLog.Record(gossip.ConnectionEvent{Event: "identified", Identity: "peer-identity", Endpoint: "wss://peer.invalid/mesh"})
	server.gossipMgr = gossip.NewManager(gossip.ManagerConfig{Unlisted: true, ConnectionLog: connectionLog})

	for _, path := range []string{"/status", "/mesh/nodes", "/mesh/status", "/stats"} {
		t.Run(path, func(t *testing.T) {
			request := httptest.NewRequest("GET", path, nil)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != 200 {
				t.Fatalf("status = %d: %s", response.Code, response.Body.String())
			}
			var body map[string]interface{}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if path == "/mesh/nodes" {
				if _, exists := body["nodes"]; exists {
					t.Fatalf("unlisted nodes response exposed list: %s", response.Body.String())
				}
				if _, exists := body["count"]; !exists {
					t.Fatalf("unlisted nodes response omitted count: %s", response.Body.String())
				}
				return
			}
			if _, exists := body["recent_connections"]; exists {
				t.Fatalf("unlisted route exposed connection history: %s", response.Body.String())
			}
			mesh, ok := body["mesh"].(map[string]interface{})
			if !ok {
				t.Fatalf("missing mesh counts: %s", response.Body.String())
			}
			if _, exists := mesh["peer_list"]; exists {
				t.Fatalf("unlisted route exposed peer_list: %s", response.Body.String())
			}
			if _, exists := mesh["peers"]; !exists {
				t.Fatalf("unlisted route omitted peer count: %s", response.Body.String())
			}
			if _, exists := mesh["recent_connections"]; exists {
				t.Fatalf("unlisted route exposed mesh connection history: %s", response.Body.String())
			}
		})
	}
}

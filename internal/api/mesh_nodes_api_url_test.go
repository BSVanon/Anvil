package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// meshNodeWithHeartbeatURL stores a heartbeat (apiURLJSON is the raw JSON
// value for api_url, or "" to omit it) and an overlay SHIP entry for the same
// identity, then returns that node from /mesh/nodes.
func meshNodeWithHeartbeatURL(t *testing.T, apiURLJSON, shipDomain string) MeshNode {
	t.Helper()
	srv := testServerWithOverlay(t)
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"node":"peer","version":"1","height":1,"peers":0,"topics":[]`
	if apiURLJSON != "" {
		payload += `,"api_url":` + apiURLJSON
	}
	payload += `}`
	env := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: payload, TTL: 300, Timestamp: time.Now().Unix()}
	env.Sign(key)
	srv.envelopeStore.StoreEphemeralDirect(env)
	if shipDomain != "" {
		if err := srv.overlayDir.AddSHIPPeerFromGossip(env.Pubkey, shipDomain, "peer", "1", "topic"); err != nil {
			t.Fatal(err)
		}
	}

	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/mesh/nodes", nil))
	var response struct {
		Nodes []MeshNode `json:"nodes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	for _, n := range response.Nodes {
		if n.Identity == env.Pubkey {
			return n
		}
	}
	t.Fatalf("peer not listed: %s", w.Body.String())
	return MeshNode{}
}

func TestMeshNodesHeartbeatAPIURLBeatsOverlayDomain(t *testing.T) {
	n := meshNodeWithHeartbeatURL(t, `"https://real.example/api/"`, "stale.example")
	if n.URL != "https://real.example/api" || !n.Evidence.HeartbeatURL || !n.Evidence.Overlay {
		t.Fatalf("url=%q evidence=%+v", n.URL, n.Evidence)
	}
}

func TestMeshNodesFallsBackToOverlayDomain(t *testing.T) {
	n := meshNodeWithHeartbeatURL(t, "", "ship.example")
	if n.URL != "ship.example" || n.Evidence.HeartbeatURL {
		t.Fatalf("url=%q evidence=%+v", n.URL, n.Evidence)
	}
}

func TestMeshNodesIgnoresInvalidHeartbeatAPIURL(t *testing.T) {
	for _, bad := range []string{`"http://insecure.example"`, `"https://u:p@x.example"`, `"https://x.example?q=1"`, `"https://x.example#f"`,
		`"https://127.0.0.1"`, `"https://169.254.169.254/latest"`, `"https://[::1]:8443"`, `"https://localhost"`, `"https://node.local"`} {
		n := meshNodeWithHeartbeatURL(t, bad, "ship.example")
		if n.URL != "ship.example" || n.Evidence.HeartbeatURL {
			t.Fatalf("%s: url=%q evidence=%+v", bad, n.URL, n.Evidence)
		}
	}
}

package gossip_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestLocallyUnlistedHTTPReplayDoesNotReachOpenPeer(t *testing.T) {
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	senderKey, _ := ec.NewPrivateKey()
	manager := gossip.NewManager(gossip.ManagerConfig{Store: store, IdentityKey: senderKey, Unlisted: true})
	t.Cleanup(manager.Stop)
	peerKey, _ := ec.NewPrivateKey()
	received := gossip.ExportUnlistedTestAddRecordingPeer(t, manager, peerKey)
	server := api.NewServer(api.ServerConfig{EnvelopeStore: store, GossipMgr: manager, AuthToken: "test-token"})

	post := func(topic string) *httptest.ResponseRecorder {
		t.Helper()
		env := &envelope.Envelope{Type: "data", Topic: topic, Payload: `{}`, TTL: 300, Timestamp: time.Now().Unix()}
		env.Sign(senderKey)
		raw, _ := env.Marshal()
		request := httptest.NewRequest(http.MethodPost, "/data", bytes.NewReader(raw))
		request.Header.Set("Authorization", "Bearer test-token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}

	if response := post("cycle5:data"); response.Code != http.StatusOK {
		t.Fatalf("ordinary replay = %d %s", response.Code, response.Body.String())
	}
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("ordinary replay did not reach the open-peer send path")
	}
	if response := post("mesh:heartbeat"); response.Code != http.StatusOK {
		t.Fatalf("heartbeat replay = %d %s", response.Code, response.Body.String())
	}
	select {
	case payload := <-received:
		t.Fatalf("locally unlisted HTTP heartbeat replay reached open peer: %x", payload)
	case <-time.After(100 * time.Millisecond):
	}
}

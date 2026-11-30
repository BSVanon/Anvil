package gossip_test

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestKnownUnlistedDurableHeartbeatStatsUseDurableBucket(t *testing.T) {
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	hiddenKey, _ := ec.NewPrivateKey()
	hiddenID := hiddenKey.PubKey().Compressed()
	manager := gossip.NewManager(gossip.ManagerConfig{Store: store})
	gossip.ExportUnlistedTestAddPeer(manager, hex.EncodeToString(hiddenID), hiddenKey.PubKey(), "")
	gossip.ExportUnlistedTestSetPeer(manager, hex.EncodeToString(hiddenID), true)

	heartbeat := &envelope.Envelope{
		Type: "data", Topic: "mesh:heartbeat", Payload: `{}`, Durable: true, TTL: 300, Timestamp: time.Now().Unix(),
	}
	heartbeat.Sign(hiddenKey)
	if err := store.Ingest(heartbeat); err != nil {
		t.Fatal(err)
	}
	headerStore, err := headers.NewTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	server := api.NewServer(api.ServerConfig{HeaderStore: headerStore, EnvelopeStore: store, GossipMgr: manager})
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/stats", nil))
	var body struct {
		Envelopes struct {
			Ephemeral int `json:"ephemeral"`
			Durable   int `json:"durable"`
		} `json:"envelopes"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Envelopes.Ephemeral != 0 || body.Envelopes.Durable != 0 {
		t.Fatalf("known-unlisted stats buckets = ephemeral:%d durable:%d, want both zero", body.Envelopes.Ephemeral, body.Envelopes.Durable)
	}
}

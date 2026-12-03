package api

import (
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
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestHiddenHeartbeatDoesNotSetReadPaymentChallenge(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	manager := gossip.NewManager(gossip.ManagerConfig{Unlisted: true})
	server := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.GossipMgr = manager
		cfg.AllowPassthrough = true
	})

	hiddenScript := identity + "ac"
	heartbeat := &envelope.Envelope{
		Type: "data", Topic: "mesh:heartbeat", Payload: `{}`, Durable: true, TTL: 300,
		Timestamp: time.Now().Unix(),
		Monetization: &envelope.Monetization{
			Model: envelope.MonetizationPassthrough, PayeeLockingScriptHex: hiddenScript, PriceSats: 7,
		},
	}
	heartbeat.Sign(key)
	if err := server.envelopeStore.Ingest(heartbeat); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/data?topic=mesh:heartbeat", "/data/subscribe?topic=mesh:heartbeat"} {
		t.Run(path, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, path, nil)
			cancelled, cancel := contextWithCancel(request)
			cancel()
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, cancelled)
			if response.Code != http.StatusOK {
				t.Fatalf("hidden heartbeat changed read status to %d: headers=%v body=%s", response.Code, response.Header(), response.Body.String())
			}
			for name, values := range response.Header() {
				if strings.Contains(strings.ToLower(strings.Join(values, ",")), strings.ToLower(identity)) {
					t.Fatalf("response header %s exposed hidden identity", name)
				}
			}
			if strings.Contains(strings.ToLower(response.Body.String()), strings.ToLower(identity)) {
				t.Fatalf("response body exposed hidden identity: %s", response.Body.String())
			}
		})
	}
}

type cycle5EnvelopeVisibility struct{ hidden string }

func (v cycle5EnvelopeVisibility) HeartbeatFilteringActive() bool { return true }
func (v cycle5EnvelopeVisibility) PublicEnvelopeAllowed(env *envelope.Envelope, _ ...envelope.Origin) bool {
	return env.Pubkey != v.hidden
}

func TestHeartbeatPaymentResolutionSelectsNextVisibleEnvelope(t *testing.T) {
	server := testServer(t)
	hiddenKey, _ := ec.NewPrivateKey()
	visibleKey, _ := ec.NewPrivateKey()
	hiddenScript := fmt.Sprintf("%xac", hiddenKey.PubKey().Compressed())
	visibleScript := fmt.Sprintf("%xac", visibleKey.PubKey().Compressed())
	base := time.Now().Unix()
	for _, item := range []struct {
		key       *ec.PrivateKey
		timestamp int64
		script    string
	}{
		{visibleKey, base, visibleScript},
		{hiddenKey, base + 1, hiddenScript},
	} {
		env := &envelope.Envelope{
			Type: "data", Topic: heartbeatTopic, Payload: `{}`, Durable: true, Timestamp: item.timestamp,
			Monetization: &envelope.Monetization{
				Model: envelope.MonetizationPassthrough, PayeeLockingScriptHex: item.script, PriceSats: 7,
			},
		}
		env.Sign(item.key)
		if err := server.envelopeStore.Ingest(env); err != nil {
			t.Fatal(err)
		}
	}

	resolver := newTopicMonetizationResolver(server.envelopeStore, cycle5EnvelopeVisibility{
		hidden: fmt.Sprintf("%x", hiddenKey.PubKey().Compressed()),
	})
	resolved := resolver.Resolve(heartbeatTopic)
	if resolved == nil || resolved.PayeeLockingScriptHex != visibleScript {
		t.Fatalf("resolved monetization = %+v, want visible script %s", resolved, visibleScript)
	}
}

func contextWithCancel(request *http.Request) (*http.Request, func()) {
	ctx, cancel := context.WithCancel(request.Context())
	return request.WithContext(ctx), cancel
}

func TestDefaultHeartbeatReadsHaveBoundedWork(t *testing.T) {
	manager := gossip.NewManager(gossip.ManagerConfig{})
	server := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.GossipMgr = manager })
	key, _ := ec.NewPrivateKey()
	base := time.Now().Unix()
	for i := 0; i < 400; i++ {
		env := &envelope.Envelope{
			Type: "data", Topic: heartbeatTopic, Payload: fmt.Sprintf(`{"n":%d}`, i),
			Durable: true, Timestamp: base - int64(i),
		}
		env.Sign(key)
		if err := server.envelopeStore.Ingest(env); err != nil {
			t.Fatal(err)
		}
	}

	var queryErr error
	var got []*envelope.Envelope
	queryAllocs := testing.AllocsPerRun(5, func() {
		got, queryErr = server.queryPublicEnvelopes(heartbeatTopic, 1, 0)
	})
	if queryErr != nil || len(got) != 1 {
		t.Fatalf("bounded query returned %d envelopes, error=%v", len(got), queryErr)
	}
	summaryAllocs := testing.AllocsPerRun(5, func() {
		counts, _, _, _ := server.publicEnvelopeSummary()
		if counts[heartbeatTopic] != 400 {
			panic("stored summary count changed")
		}
	})
	if queryAllocs > 256 || summaryAllocs > 256 {
		t.Fatalf("default heartbeat work grew with history: query allocations=%.0f summary allocations=%.0f", queryAllocs, summaryAllocs)
	}
}

func TestLocallyUnlistedDurableHeartbeatStatsUseDurableBucket(t *testing.T) {
	manager := gossip.NewManager(gossip.ManagerConfig{Unlisted: true})
	server := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.GossipMgr = manager })
	key, _ := ec.NewPrivateKey()
	heartbeat := &envelope.Envelope{
		Type: "data", Topic: heartbeatTopic, Payload: `{}`, Durable: true, TTL: 300, Timestamp: time.Now().Unix(),
	}
	heartbeat.Sign(key)
	if err := server.envelopeStore.Ingest(heartbeat); err != nil {
		t.Fatal(err)
	}

	response := getAsClient(t, server, "/stats", nil)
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
		t.Fatalf("public stats buckets = ephemeral:%d durable:%d, want both zero", body.Envelopes.Ephemeral, body.Envelopes.Durable)
	}
}

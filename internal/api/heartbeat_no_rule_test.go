package api

import (
	"bytes"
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

const heartbeatSecret = "secret-heartbeat-payload"

// postSigned POSTs a signed envelope to /data and requires acceptance.
func postSigned(t *testing.T, server *Server, key *ec.PrivateKey, topic, payload string, ts int64, mon *envelope.Monetization) {
	t.Helper()
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, Durable: true, Timestamp: ts, Monetization: mon}
	env.Sign(key)
	body, _ := json.Marshal(env)
	req := httptest.NewRequest(http.MethodPost, "/data", bytes.NewReader(body))
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated && rec.Code != http.StatusAccepted {
		t.Fatalf("POST /data %s = %d: %s", topic, rec.Code, rec.Body.String())
	}
}

func tokenMonetization(t *testing.T) *envelope.Monetization {
	t.Helper()
	issuer, _ := ec.NewPrivateKey()
	return &envelope.Monetization{Model: envelope.MonetizationToken, AuthPubkey: fmt.Sprintf("%x", issuer.PubKey().Compressed())}
}

// readStatus issues an anonymous GET; an SSE stream gets a cancelled context
// so the handler returns after its gates have answered.
func readStatus(server *Server, path string) (int, string) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "localhost"
	req, cancel := contextWithCancel(req)
	if strings.HasPrefix(path, "/data/subscribe") {
		cancel()
	}
	defer cancel()
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func heartbeatPaths() []string {
	return []string{"/data?topic=mesh:heartbeat", "/data/subscribe?topic=mesh:heartbeat"}
}

// The unlisted node: a flood of hidden heartbeats from other keys plus one
// visible, newer token-model heartbeat never turns into a topic rule.
func TestUnlistedHeartbeatReadsCarryNoTopicRule(t *testing.T) {
	nodeKey, _ := ec.NewPrivateKey()
	for _, gating := range []bool{true, false} {
		t.Run(fmt.Sprintf("token_gating=%v", gating), func(t *testing.T) {
			manager := gossip.NewManager(gossip.ManagerConfig{Unlisted: true, IdentityKey: nodeKey})
			server := testServerWithConfig(t, func(cfg *ServerConfig) {
				cfg.GossipMgr = manager
				cfg.AllowTokenGating = gating
			})
			now := time.Now().Unix()
			for i := 0; i < 300; i++ {
				other, _ := ec.NewPrivateKey()
				postSigned(t, server, other, heartbeatTopic, `{"n":1}`, now+int64(i), nil)
			}
			postSigned(t, server, nodeKey, heartbeatTopic, heartbeatSecret, now+500, tokenMonetization(t))
			for _, path := range heartbeatPaths() {
				code, body := readStatus(server, path)
				if code != http.StatusOK {
					t.Fatalf("GET %s = %d, want 200: %s", path, code, body)
				}
				if strings.Contains(body, heartbeatSecret) {
					t.Fatalf("GET %s exposed a monetized heartbeat payload: %s", path, body)
				}
			}
		})
	}
}

// The listed node: an anonymous, visible, newer token-model heartbeat used
// to make every reader answer 401 (token gating on).
func TestListedHeartbeatReadIgnoresTokenModelEnvelope(t *testing.T) {
	for _, gating := range []bool{true, false} {
		t.Run(fmt.Sprintf("token_gating=%v", gating), func(t *testing.T) {
			server := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.AllowTokenGating = gating })
			anon, _ := ec.NewPrivateKey()
			postSigned(t, server, anon, heartbeatTopic, heartbeatSecret, time.Now().Unix()+500, tokenMonetization(t))
			for _, path := range heartbeatPaths() {
				code, body := readStatus(server, path)
				if code != http.StatusOK {
					t.Fatalf("GET %s = %d, want 200: %s", path, code, body)
				}
				if strings.Contains(body, heartbeatSecret) {
					t.Fatalf("GET %s exposed a monetized heartbeat payload: %s", path, body)
				}
			}
		})
	}
}

// With a node price the heartbeat read owes only that price, never a topic's.
func TestHeartbeatReadOwesOnlyNodePrice(t *testing.T) {
	server := NewServer(withEarnings(t, ServerConfig{
		PaymentSatoshis: 100, PayeeScriptHex: testPayeeScript(t), AllowTokenGating: true,
	}))
	for _, path := range heartbeatPaths() {
		code, _ := readStatus(server, path)
		if code != http.StatusPaymentRequired {
			t.Fatalf("priced node GET %s = %d, want 402 (node price)", path, code)
		}
	}
}

// Any other topic keeps its topic rule, so the exemption is the heartbeat topic only.
func TestOtherTopicStillGetsTokenRule(t *testing.T) {
	server := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.AllowTokenGating = true })
	key, _ := ec.NewPrivateKey()
	postSigned(t, server, key, "app:gated", `{}`, time.Now().Unix(), tokenMonetization(t))
	if code, body := readStatus(server, "/data?topic=app:gated"); code != http.StatusUnauthorized {
		t.Fatalf("token-model topic GET = %d, want 401: %s", code, body)
	}
}

// Resolve(heartbeatTopic) must answer before any store read.
func TestResolveHeartbeatNeverReadsStore(t *testing.T) {
	server := testServer(t)
	key, _ := ec.NewPrivateKey()
	postSigned(t, server, key, heartbeatTopic, `{}`, time.Now().Unix(), tokenMonetization(t))
	resolver := newTopicMonetizationResolver(server.envelopeStore, nil)
	resolver.store = nil // any read would panic on the nil store
	if got := resolver.Resolve(heartbeatTopic); got != nil {
		t.Fatalf("Resolve(heartbeat) = %+v, want nil", got)
	}
}

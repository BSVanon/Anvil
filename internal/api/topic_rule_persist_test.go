package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// ruleServerOn is ruleServer over a given envelope store.
func ruleServerOn(t *testing.T, es *envelope.Store) *Server {
	t.Helper()
	srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.AuthToken = "rule-token"; cfg.EnvelopeStore = es })
	srv.tokenGate = NewTokenGate(NewTopicMonetizationResolver(es), true)
	srv.paymentGate = testGateWithAppPayments(t, 0, es)
	srv.mux = http.NewServeMux()
	srv.routes()
	return srv
}

func postEphemeralSigned(t *testing.T, srv *Server, key *ec.PrivateKey, topic, payload string, ttl int, ts int64, mon *envelope.Monetization) {
	t.Helper()
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, TTL: ttl, Timestamp: ts, Monetization: mon}
	env.Sign(key)
	body, _ := json.Marshal(env)
	req := httptest.NewRequest(http.MethodPost, "/data", bytes.NewReader(body))
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body.String())
	}
}

// B-1 over HTTP: A claims with an ephemeral envelope, the node restarts, B
// posts one durable rule envelope; the 402 still names A's payee.
func TestEphemeralClaimSurvivesRestartOverHTTP(t *testing.T) {
	dir := t.TempDir()
	es, err := envelope.NewStore(dir, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := ec.NewPrivateKey()
	b, _ := ec.NewPrivateKey()
	srv := ruleServerOn(t, es)
	postEphemeralSigned(t, srv, a, "app:feed", `{"a":1}`, 600, time.Now().Unix(), passthrough(appPayeeScript(), 50))
	if ch := getChallenge(t, srv, http.MethodGet, "/data?topic=app:feed"); ch.PayeeLockingScriptHex != appPayeeScript() {
		t.Fatalf("A's claim not applied: %s", ch.PayeeLockingScriptHex)
	}
	es.Close()
	es, err = envelope.NewStore(dir, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close()
	srv = ruleServerOn(t, es)
	postSigned(t, srv, b, "app:feed", `{"b":1}`, time.Now().Unix(), passthrough(otherAppScript(), 50))
	ch := getChallenge(t, srv, http.MethodGet, "/data?topic=app:feed")
	if ch.PayeeLockingScriptHex != appPayeeScript() {
		t.Fatalf("402 names %s after the restart, want A's payee", ch.PayeeLockingScriptHex)
	}
}

// A keeps posting older and timestamp-0 envelopes while its first one lapses:
// B's durable envelope cannot take the topic.
func TestKeepAliveHoldsTheTopicOverHTTP(t *testing.T) {
	es, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close()
	srv := ruleServerOn(t, es)
	a, _ := ec.NewPrivateKey()
	b, _ := ec.NewPrivateKey()
	now := time.Now().Unix()
	postEphemeralSigned(t, srv, a, "app:keep", `{"a":1}`, 1, now, passthrough(appPayeeScript(), 50))
	postEphemeralSigned(t, srv, a, "app:keep", `{"a":2}`, 600, now-500, nil)
	postEphemeralSigned(t, srv, a, "app:keep", `{"a":3}`, 600, 0, passthrough(otherAppScript(), 1))
	time.Sleep(1200 * time.Millisecond)
	postSigned(t, srv, b, "app:keep", `{"b":1}`, time.Now().Unix(), passthrough(otherAppScript(), 50))
	ch := getChallenge(t, srv, http.MethodGet, "/data?topic=app:keep")
	if ch.PayeeLockingScriptHex != appPayeeScript() || ch.AmountSats != 50 {
		t.Fatalf("402 names %s for %d, want A's payee for 50", ch.PayeeLockingScriptHex, ch.AmountSats)
	}
}

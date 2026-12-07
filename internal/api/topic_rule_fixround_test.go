package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func anonGet(srv *Server, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// An operator-only pin names a signer that never published on the topic. An
// anonymous caller must see exactly the no-pin answer: S appears nowhere.
func TestDiscoveryDoesNotPublishAnOperatorOnlyPin(t *testing.T) {
	srv := ruleServer(t)
	a, _ := ec.NewPrivateKey()
	s, _ := ec.NewPrivateKey()
	postSigned(t, srv, a, "app:quiet", `{"a":1}`, time.Now().Unix()-5, nil)

	set, _ := json.Marshal(map[string]string{"topic": "app:quiet", "signer": pubHex(s)})
	if rec := tokenAdminRequest(srv, http.MethodPut, "/admin/topic-rules", "rule-token", string(set)); rec.Code != http.StatusOK {
		t.Fatalf("set = %d %s", rec.Code, rec.Body.String())
	}
	rec := anonGet(srv, "/topics/app:quiet")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /topics = %d %s", rec.Code, rec.Body.String())
	}
	var all strings.Builder
	all.WriteString(rec.Body.String())
	for k, v := range rec.Header() {
		all.WriteString(k + ": " + strings.Join(v, ",") + "\n")
	}
	if strings.Contains(strings.ToLower(all.String()), pubHex(s)) {
		t.Fatalf("anonymous discovery published the operator-only signer: %s", all.String())
	}
	var wrapped struct {
		Topic TopicInfo `json:"topic"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wrapped); err != nil || wrapped.Topic.Publisher != pubHex(a) {
		t.Fatalf("publisher = %q, want the real stored publisher %s (%v)", wrapped.Topic.Publisher, pubHex(a), err)
	}

	// The operator still sees the pin; once the signer publishes, everyone does.
	req := httptest.NewRequest(http.MethodGet, "/topics/app:quiet", nil)
	req.Header.Set("X-Anvil-Auth", "rule-token")
	op := httptest.NewRecorder()
	srv.Handler().ServeHTTP(op, req)
	if !strings.Contains(op.Body.String(), pubHex(s)) {
		t.Fatalf("operator discovery lacks the pinned signer: %s", op.Body.String())
	}
	postSigned(t, srv, s, "app:quiet", `{"s":1}`, time.Now().Unix(), nil)
	if rec := anonGet(srv, "/topics/app:quiet"); !strings.Contains(rec.Body.String(), pubHex(s)) {
		t.Fatalf("published signer missing from discovery: %s", rec.Body.String())
	}
}

// A pin read fault answers 503 (retryable), never the node's own 402 and
// never a free 200: the app rule that governs this topic could not be read.
func TestPinReadFaultAnswers503NotNodePrice(t *testing.T) {
	es, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	srv := ruleServerOn(t, es)
	a, _ := ec.NewPrivateKey()
	postSigned(t, srv, a, "app:fault", `{"a":1}`, time.Now().Unix(), passthrough(appPayeeScript(), 50))
	srv.paymentGate = testGateWithAppPayments(t, 100, es) // the node prices reads at 100
	srv.mux = http.NewServeMux()
	srv.routes()
	if ch := getChallenge(t, srv, http.MethodGet, "/data?topic=app:fault"); ch.PayeeLockingScriptHex != appPayeeScript() {
		t.Fatalf("setup: challenge payee %s", ch.PayeeLockingScriptHex)
	}
	es.Close()
	rec := anonGet(srv, "/data?topic=app:fault")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("pin read fault = %d %s, want 503", rec.Code, rec.Body.String())
	}
	var body struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Code != "ERR_TOPIC_RULE_UNAVAILABLE" {
		t.Fatalf("503 body = %s", rec.Body.String())
	}
}

// The ingest route answers a server error, not 200 accepted, when an
// ephemeral rule envelope's pin cannot be recorded; nothing is stored.
func TestIngestRefusesRuleEnvelopeWhenPinCannotBeRecorded(t *testing.T) {
	es, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	srv := ruleServerOn(t, es)
	es.Close()
	a, _ := ec.NewPrivateKey()
	env := &envelope.Envelope{Type: "data", Topic: "app:fault", Payload: "x", TTL: 600, Timestamp: time.Now().Unix(), Monetization: passthrough(appPayeeScript(), 50)}
	env.Sign(a)
	body, _ := json.Marshal(env)
	req := httptest.NewRequest(http.MethodPost, "/data", bytes.NewReader(body))
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST on a failed store = %d %s, want 503", rec.Code, rec.Body.String())
	}
}

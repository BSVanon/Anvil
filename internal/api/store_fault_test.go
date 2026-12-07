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

func faultBody(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("not a coded error: %s", rec.Body.String())
	}
	return body.Code
}

// A durable ingest whose store fails (no pin involved) answers a retryable
// 503 with a coded error, not the permanent 422, and no raw error text.
func TestIngestDurableStoreFaultAnswers503(t *testing.T) {
	es, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	srv := ruleServerOn(t, es)
	es.Close()
	a, _ := ec.NewPrivateKey()
	env := &envelope.Envelope{Type: "data", Topic: "app:fault", Payload: "x", Durable: true, Timestamp: time.Now().Unix()}
	env.Sign(a)
	body, _ := json.Marshal(env)
	req := httptest.NewRequest(http.MethodPost, "/data", bytes.NewReader(body))
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || faultBody(t, rec) != "ERR_STORE_UNAVAILABLE" {
		t.Fatalf("POST /data durable on a failed store = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("leveldb")) || bytes.Contains(rec.Body.Bytes(), []byte("closed")) {
		t.Fatalf("raw error text in the body: %s", rec.Body.String())
	}
}

// The operator publish route types a store fault the same way.
func TestAdminPublishStoreFaultAnswers503(t *testing.T) {
	es, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	srv := ruleServerOn(t, es)
	srv.signingKey, _ = ec.NewPrivateKey()
	es.Close()
	payload := `{"type":"data","topic":"app:fault","payload":"x","durable":true}`
	rec := tokenAdminRequest(srv, http.MethodPost, "/node/publish", "rule-token", payload)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || faultBody(t, rec) != "ERR_STORE_UNAVAILABLE" {
		t.Fatalf("node publish on a failed store = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("leveldb")) {
		t.Fatalf("raw error text in the body: %s", rec.Body.String())
	}
}

// A validation refusal keeps its 422.
func TestIngestValidationRefusalStays422(t *testing.T) {
	srv := ruleServer(t)
	a, _ := ec.NewPrivateKey()
	env := &envelope.Envelope{Type: "data", Topic: "app:x", Payload: "x", Durable: true, Timestamp: time.Now().Unix() + 999999}
	env.Sign(a)
	body, _ := json.Marshal(env)
	req := httptest.NewRequest(http.MethodPost, "/data", bytes.NewReader(body))
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("far-future refusal = %d %s, want 422", rec.Code, rec.Body.String())
	}
}

// An undecodable stored pin answers GET, HEAD and subscribe with 503 until the
// operator sets or clears the pin; it is never the node price, a free read, or
// a token-less pass.
func TestUndecodablePinAnswers503ThenOperatorRepairs(t *testing.T) {
	es, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	srv := ruleServerOn(t, es)
	a, _ := ec.NewPrivateKey()
	postSigned(t, srv, a, "app:dmg", `{"a":1}`, time.Now().Unix(), passthrough(appPayeeScript(), 50))
	srv.paymentGate = testGateWithAppPayments(t, 100, es)
	srv.mux = http.NewServeMux()
	srv.routes()
	if err := es.DamageRulePinForTest("app:dmg"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/data?topic=app:dmg"},
		{http.MethodHead, "/data?topic=app:dmg"},
		{http.MethodGet, "/data/subscribe?topic=app:dmg"},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
			t.Fatalf("%s %s on a damaged pin = %d %s, want 503", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	if rec := tokenAdminRequest(srv, http.MethodDelete, "/admin/topic-rules?topic=app:dmg", "rule-token", ""); rec.Code != http.StatusOK {
		t.Fatalf("operator clear on a damaged pin = %d %s", rec.Code, rec.Body.String())
	}
	if rec := anonGet(srv, "/data?topic=app:dmg"); rec.Code == http.StatusServiceUnavailable {
		t.Fatalf("still 503 after the operator cleared the pin: %s", rec.Body.String())
	}
	if err := es.DamageRulePinForTest("app:dmg"); err != nil {
		t.Fatal(err)
	}
	set, _ := json.Marshal(map[string]string{"topic": "app:dmg", "signer": pubHex(a)})
	if rec := tokenAdminRequest(srv, http.MethodPut, "/admin/topic-rules", "rule-token", string(set)); rec.Code != http.StatusOK {
		t.Fatalf("operator set on a damaged pin = %d %s", rec.Code, rec.Body.String())
	}
	if rec := anonGet(srv, "/data?topic=app:dmg"); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("after the operator set = %d %s, want the app's 402", rec.Code, rec.Body.String())
	}
}

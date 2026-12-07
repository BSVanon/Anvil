package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// An expiring-pin count read fault on POST /data is the retryable coded 503,
// with no raw error text, and the same envelope is accepted once it clears.
func TestIngestPinCountFaultAnswers503(t *testing.T) {
	es, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { es.Close() })
	srv := ruleServerOn(t, es)
	a, _ := ec.NewPrivateKey()
	env := &envelope.Envelope{Type: "data", Topic: "app:cntfault", Payload: "x", TTL: 600, Timestamp: time.Now().Unix(),
		Monetization: &envelope.Monetization{Model: envelope.MonetizationToken, AuthPubkey: pubHex(a)}}
	env.Sign(a)
	body, _ := json.Marshal(env)
	post := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/data", bytes.NewReader(body))
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	envelope.SetPinCountFaultForTest(errors.New("injected leveldb scan fault"))
	t.Cleanup(func() { envelope.SetPinCountFaultForTest(nil) })
	rec := post()
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || faultBody(t, rec) != "ERR_TOPIC_RULE_UNAVAILABLE" {
		t.Fatalf("POST /data on a count fault = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("injected")) || bytes.Contains(rec.Body.Bytes(), []byte("leveldb")) {
		t.Fatalf("raw error text in the body: %s", rec.Body.String())
	}
	envelope.SetPinCountFaultForTest(nil)
	if rec := post(); rec.Code >= 400 {
		t.Fatalf("POST /data after the fault cleared = %d %s", rec.Code, rec.Body.String())
	}
}

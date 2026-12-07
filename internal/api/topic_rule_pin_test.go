package api

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func pubHex(key *ec.PrivateKey) string { return hex.EncodeToString(key.PubKey().Compressed()) }

func ruleServer(t *testing.T) *Server {
	t.Helper()
	srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.AuthToken = "rule-token" })
	srv.tokenGate = NewTokenGate(NewTopicMonetizationResolver(srv.envelopeStore), true)
	srv.paymentGate = testGateWithAppPayments(t, 0, srv.envelopeStore)
	srv.mux = http.NewServeMux()
	srv.routes()
	return srv
}

func TestPostDataRefusesFarFutureTimestamp(t *testing.T) {
	srv := testServer(t)
	key, _ := ec.NewPrivateKey()
	post := func(ts int64) *httptest.ResponseRecorder {
		env := &envelope.Envelope{Type: "data", Topic: "app:future", Payload: "x", Durable: true, Timestamp: ts}
		env.Sign(key)
		body, _ := json.Marshal(env)
		req := httptest.NewRequest(http.MethodPost, "/data", strings.NewReader(string(body)))
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	rec := post(time.Now().Unix() + 3600)
	if rec.Code != http.StatusUnprocessableEntity || strings.TrimSpace(rec.Body.String()) != `{"error":"envelope rejected"}` {
		t.Fatalf("far-future POST = %d %s, want 422 with the existing fixed body", rec.Code, rec.Body.String())
	}
	if rec := post(time.Now().Unix() + 60); rec.Code != http.StatusOK {
		t.Fatalf("a timestamp inside the skew = %d %s", rec.Code, rec.Body.String())
	}
}

// App A pins a rule; anonymous B posts newer, non-future envelopes with its
// own payee and its own token rule. Readers still get A's rule, and B's own
// payload is still redacted by B's own rule.
func TestAnonymousSignerCannotTakeOverTopicRule(t *testing.T) {
	a, _ := ec.NewPrivateKey()
	b, _ := ec.NewPrivateKey()
	for _, kind := range []string{"passthrough", "token"} {
		t.Run(kind, func(t *testing.T) {
			srv := ruleServer(t)
			now := time.Now().Unix()
			aRule := passthrough(appPayeeScript(), 50)
			if kind == "token" {
				aRule = tokenModel(a)
			}
			postSigned(t, srv, a, "app:mine", `{"a":"a-payload"}`, now-60, aRule)
			postSigned(t, srv, b, "app:mine", `{"b":"b-payload"}`, now, passthrough(otherAppScript(), 1))
			postSigned(t, srv, b, "app:mine", `{"b":"b-token"}`, now+1, tokenModel(b))

			if kind == "passthrough" {
				ch := getChallenge(t, srv, http.MethodGet, "/data?topic=app:mine")
				if ch.PayeeLockingScriptHex != appPayeeScript() || ch.AmountSats != 50 {
					t.Fatalf("challenge names %s for %d, want A's payee for 50", ch.PayeeLockingScriptHex, ch.AmountSats)
				}
				_, envs := payAndQuery(t, srv, "/data?topic=app:mine", 50)
				seen := payloadsByMarker(envs, "a-payload", "b-payload", "b-token")
				if !seen["a-payload"] || seen["b-payload"] || seen["b-token"] {
					t.Fatalf("paying A's price: unlocked %v, want only A's payload", seen)
				}
				return
			}
			if code, _ := readStatus(srv, "/data?topic=app:mine"); code != http.StatusUnauthorized {
				t.Fatalf("anonymous read = %d, want 401 per A's token rule", code)
			}
			if code, _ := queryWithAppToken(t, srv, "/data?topic=app:mine", mintAppToken(b, "app:mine")); code == http.StatusOK {
				t.Fatal("B's own token was accepted on A's topic")
			}
			code, envs := queryWithAppToken(t, srv, "/data?topic=app:mine", mintAppToken(a, "app:mine"))
			seen := payloadsByMarker(envs, "a-payload", "b-payload", "b-token")
			if code != http.StatusOK || !seen["a-payload"] || seen["b-payload"] || seen["b-token"] {
				t.Fatalf("A's token: %d unlocked %v, want only A's payload (B's stays redacted by B's rule)", code, seen)
			}
		})
	}
}

// Resolve reads one pin: 2,000 newer envelopes from other keys do not hide A's rule.
func TestFloodOfOtherKeysCannotHideTopicRule(t *testing.T) {
	srv := ruleServer(t)
	a, _ := ec.NewPrivateKey()
	now := time.Now().Unix()
	seedEnvelopeBy(t, srv.envelopeStore, a, "app:flood", `{"a":"a-payload"}`, now-1000, passthrough(appPayeeScript(), 50))
	for i := 0; i < 2000; i++ {
		other, _ := ec.NewPrivateKey()
		seedEnvelopeBy(t, srv.envelopeStore, other, "app:flood", `{"n":1}`, now-500+int64(i%400), passthrough(otherAppScript(), 1))
	}
	if got := NewTopicMonetizationResolver(srv.envelopeStore).Resolve("app:flood"); got == nil || got.PayeeLockingScriptHex != appPayeeScript() {
		t.Fatalf("Resolve after the flood = %+v, want A's rule", got)
	}
	if ch := getChallenge(t, srv, http.MethodGet, "/data?topic=app:flood"); ch.PayeeLockingScriptHex != appPayeeScript() {
		t.Fatalf("challenge payee = %s, want A's", ch.PayeeLockingScriptHex)
	}
}

func TestAdminTopicRulesOverrideListAndClear(t *testing.T) {
	srv := ruleServer(t)
	srv.admin.cfg.TopicRuleDeclared = map[string]string{"app:declared": "02" + strings.Repeat("11", 32)}
	a, _ := ec.NewPrivateKey()
	b, _ := ec.NewPrivateKey()
	now := time.Now().Unix()
	postSigned(t, srv, a, "app:over", `{"a":"a-payload"}`, now-60, passthrough(appPayeeScript(), 50))
	postSigned(t, srv, b, "app:over", `{"b":"b-payload"}`, now-90, passthrough(otherAppScript(), 7))
	admin := func(method, path, body string) *httptest.ResponseRecorder {
		return tokenAdminRequest(srv, method, path, "rule-token", body)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/admin/topic-rules", ""},
		{http.MethodPut, "/admin/topic-rules", `{"topic":"app:over","signer":"` + pubHex(b) + `"}`},
		{http.MethodDelete, "/admin/topic-rules?topic=app:over", ""},
	} {
		if rec := tokenAdminRequest(srv, tc.method, tc.path, "wrong-token", tc.body); rec.Code == http.StatusOK {
			t.Fatalf("%s %s accepted a non-operator", tc.method, tc.path)
		}
		if rec := tokenAdminRequest(srv, tc.method, tc.path, "", tc.body); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without credentials = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}
	if rec := admin(http.MethodPut, "/admin/topic-rules", `{"topic":"app:over","signer":"not-a-key"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad signer = %d", rec.Code)
	}
	rec := admin(http.MethodPut, "/admin/topic-rules", `{"topic":"app:over","signer":"`+pubHex(b)+`"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"source":"operator"`) {
		t.Fatalf("set = %d %s", rec.Code, rec.Body.String())
	}
	if ch := getChallenge(t, srv, http.MethodGet, "/data?topic=app:over"); ch.PayeeLockingScriptHex != otherAppScript() || ch.AmountSats != 7 {
		t.Fatalf("after the override the challenge names %s for %d, want B's payee for 7", ch.PayeeLockingScriptHex, ch.AmountSats)
	}
	rec = admin(http.MethodGet, "/admin/topic-rules", "")
	var list adminTopicRulesList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != http.StatusOK || list.Total != 1 || len(list.Rules) != 1 {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	if r := list.Rules[0]; r.Topic != "app:over" || r.Signer != pubHex(b) || r.Source != "operator" || r.Model != "passthrough" || r.PriceSats != 7 || r.Declared {
		t.Fatalf("listed rule = %+v", r)
	}
	if strings.Contains(rec.Body.String(), otherAppScript()) || strings.Contains(rec.Body.String(), "auth_pubkey") {
		t.Fatalf("the listing carries a payee script or token key: %s", rec.Body.String())
	}
	if _, err := srv.envelopeStore.SetTopicRuleSigner("app:declared", pubHex(a)); err != nil {
		t.Fatal(err)
	}
	if rec := admin(http.MethodDelete, "/admin/topic-rules?topic=app:declared", ""); !strings.Contains(rec.Body.String(), `"declared":true`) {
		t.Fatalf("clearing a declared topic = %d %s, want declared:true", rec.Code, rec.Body.String())
	}
	rec = admin(http.MethodDelete, "/admin/topic-rules?topic=app:over", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"cleared":true`) {
		t.Fatalf("clear = %d %s", rec.Code, rec.Body.String())
	}
	if rec := admin(http.MethodDelete, "/admin/topic-rules", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("clear without a topic = %d", rec.Code)
	}
	postSigned(t, srv, a, "app:over", `{"a":"again"}`, now, passthrough(appPayeeScript(), 50))
	if ch := getChallenge(t, srv, http.MethodGet, "/data?topic=app:over"); ch.PayeeLockingScriptHex != appPayeeScript() {
		t.Fatalf("after a clear the next rule-bearing envelope pins anew; challenge names %s", ch.PayeeLockingScriptHex)
	}
}

func TestAdminTopicRulesPreflight(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token"})
	t.Cleanup(srv.Close)
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		request := httptest.NewRequest(http.MethodOptions, "/admin/topic-rules", nil)
		request.Header.Set("Origin", "https://client.invalid")
		request.Header.Set("Access-Control-Request-Method", method)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, request)
		if rec.Code != http.StatusNoContent || !headerHasToken(rec.Header().Get("Access-Control-Allow-Methods"), method) {
			t.Fatalf("preflight %s = %d, allow %q", method, rec.Code, rec.Header().Get("Access-Control-Allow-Methods"))
		}
	}
}

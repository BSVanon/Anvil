package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// GET /topics/{topic} reports the pinned rule-setter and price, the same
// record the 402 reads, not the newest envelope's.
func TestTopicDiscoveryReportsThePinnedRule(t *testing.T) {
	srv := ruleServer(t)
	a, _ := ec.NewPrivateKey()
	b, _ := ec.NewPrivateKey()
	now := time.Now().Unix()
	postSigned(t, srv, a, "app:disc", `{"a":1}`, now-60, passthrough(appPayeeScript(), 50))
	postSigned(t, srv, b, "app:disc", `{"b":1}`, now, passthrough(otherAppScript(), 7))
	req := httptest.NewRequest(http.MethodGet, "/topics/app:disc", nil)
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var wrapped struct {
		Topic TopicInfo `json:"topic"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &wrapped) != nil {
		t.Fatalf("GET /topics = %d %s", rec.Code, rec.Body.String())
	}
	info := wrapped.Topic
	if info.Price != 50 || info.Publisher != pubHex(a) {
		t.Fatalf("discovery shows price %d publisher %s, want A's 50 and A", info.Price, info.Publisher)
	}
}

// A topic longer than any old limit and holding spaces can be set, listed and
// cleared through the operator routes.
func TestAdminTopicRulesAcceptAnyEnvelopeTopic(t *testing.T) {
	srv := ruleServer(t)
	a, _ := ec.NewPrivateKey()
	topic := "x:long topic " + strings.Repeat("t", 400)
	admin := func(method, path, body string) *httptest.ResponseRecorder {
		return tokenAdminRequest(srv, method, path, "rule-token", body)
	}
	set, _ := json.Marshal(map[string]string{"topic": topic, "signer": pubHex(a)})
	if rec := admin(http.MethodPut, "/admin/topic-rules", string(set)); rec.Code != http.StatusOK {
		t.Fatalf("set = %d %s", rec.Code, rec.Body.String())
	}
	if rec := admin(http.MethodGet, "/admin/topic-rules", ""); !strings.Contains(rec.Body.String(), topic) {
		t.Fatalf("list lacks the long topic: %s", rec.Body.String())
	}
	rec := admin(http.MethodDelete, "/admin/topic-rules?topic="+url.QueryEscape(topic), "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"cleared":true`) {
		t.Fatalf("clear = %d %s", rec.Code, rec.Body.String())
	}
}

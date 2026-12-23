package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// alertProbeRig is a server whose three targets record every test they get.
type alertProbeRig struct {
	srv     *Server
	mu      sync.Mutex
	calls   []string
	results map[string]string // target -> code the sender answers
	pending []string
	now     time.Time
	raw     string // the last answer's body, as written
}

func newAlertProbeRig(t *testing.T, configured ...string) *alertProbeRig {
	t.Helper()
	rig := &alertProbeRig{results: map[string]string{}, now: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)}
	sender := func(target string) func(context.Context) string {
		return func(context.Context) string {
			rig.mu.Lock()
			defer rig.mu.Unlock()
			rig.calls = append(rig.calls, target)
			return rig.results[target]
		}
	}
	var test AlertTestConfig
	for _, target := range configured {
		switch target {
		case "webhook":
			test.Webhook = sender(target)
		case "ping":
			test.Ping = sender(target)
		case "fail":
			test.Fail = sender(target)
		}
	}
	rig.srv = NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		AlertTest:         test,
		RestartNeededKeys: func() []string { return rig.pending },
		Now:               func() time.Time { return rig.now },
	}})
	t.Cleanup(rig.srv.Close)
	return rig
}

func (r *alertProbeRig) post(body string) (int, map[string]any, http.Header) {
	response := tokenAdminRequest(r.srv, http.MethodPost, "/admin/alerts/test", "token", body)
	var out map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &out)
	r.raw = strings.TrimSpace(response.Body.String())
	return response.Code, out, response.Header()
}

func (r *alertProbeRig) called() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.calls, ",")
}

func (r *alertProbeRig) advance(d time.Duration) { r.now = r.now.Add(d) }

func resultsOf(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, _ := body["results"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		out = append(out, item.(map[string]any))
	}
	return out
}

// No body means every configured target except fail, in the order webhook, ping.
func TestAdminAlertTestDefaultsToConfiguredTargetsWithoutFail(t *testing.T) {
	rig := newAlertProbeRig(t, "fail", "ping", "webhook")
	rig.results["ping"] = "timeout"
	code, body, _ := rig.post("")
	if code != http.StatusOK {
		t.Fatalf("status = %d %v", code, body)
	}
	results := resultsOf(t, body)
	if len(results) != 2 || results[0]["target"] != "webhook" || results[0]["sent"] != true || results[0]["error"] != nil ||
		results[1]["target"] != "ping" || results[1]["sent"] != false || results[1]["error"] != "timeout" {
		t.Fatalf("results = %v", results)
	}
	if got := rig.called(); got != "webhook,ping" {
		t.Fatalf("senders called = %q", got)
	}
	if rig.raw != `{"results":[{"target":"webhook","sent":true},{"target":"ping","sent":false,"error":"timeout"}]}` {
		t.Fatalf("answer = %s", rig.raw)
	}
}

func TestAdminAlertTestOnlyConfiguredTargetsAreDefaultAndEmptyTargetsIsNoBody(t *testing.T) {
	rig := newAlertProbeRig(t, "ping")
	code, body, _ := rig.post(`{"targets":[]}`)
	if got := resultsOf(t, body); code != http.StatusOK || len(got) != 1 || got[0]["target"] != "ping" {
		t.Fatalf("empty targets = %d %v", code, body)
	}
}

// Named targets are collapsed and answered in the fixed order; fail runs only
// when named.
func TestAdminAlertTestNamedTargetsCollapseDuplicatesAndKeepOrder(t *testing.T) {
	rig := newAlertProbeRig(t, "webhook", "ping", "fail")
	code, body, _ := rig.post(`{"targets":["fail","webhook","fail","webhook"]}`)
	results := resultsOf(t, body)
	if code != http.StatusOK || len(results) != 2 || results[0]["target"] != "webhook" || results[1]["target"] != "fail" {
		t.Fatalf("answer = %d %v", code, body)
	}
	if got := rig.called(); got != "webhook,fail" {
		t.Fatalf("senders called = %q", got)
	}
}

func TestAdminAlertTestRefusesBadRequests(t *testing.T) {
	for name, body := range map[string]string{
		"unknown target": `{"targets":["email"]}`, "unknown field": `{"targets":["webhook"],"url":"x"}`,
		"wrong type": `{"targets":"webhook"}`, "not json": `nope`, "trailing": `{} {}`, "cut off": `{"targets":[`,
	} {
		t.Run(name, func(t *testing.T) {
			rig := newAlertProbeRig(t, "webhook", "ping", "fail")
			code, out, _ := rig.post(body)
			if code != http.StatusBadRequest || out["code"] != "ERR_ALERT_TEST_INVALID" {
				t.Fatalf("answer = %d %v", code, out)
			}
			if rig.called() != "" {
				t.Fatalf("a refused request sent %q", rig.called())
			}
			// a refusal does not consume the rate limit
			if code, _, _ := rig.post(`{"targets":["webhook"]}`); code != http.StatusOK {
				t.Fatalf("test after a refusal = %d", code)
			}
		})
	}
	rig := newAlertProbeRig(t, "webhook")
	huge := `{"targets":["` + strings.Repeat("a", maxAdminJSONBody) + `"]}`
	if code, _, _ := rig.post(huge); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d", code)
	}
}

func TestAdminAlertTestNotConfigured(t *testing.T) {
	rig := newAlertProbeRig(t, "webhook")
	for name, body := range map[string]string{"named": `{"targets":["webhook","ping"]}`, "fail": `{"targets":["fail"]}`} {
		code, out, _ := rig.post(body)
		if code != http.StatusConflict || out["code"] != "ERR_ALERT_TEST_NOT_CONFIGURED" {
			t.Fatalf("%s = %d %v", name, code, out)
		}
	}
	none := newAlertProbeRig(t)
	if code, out, _ := none.post(""); code != http.StatusConflict || out["code"] != "ERR_ALERT_TEST_NOT_CONFIGURED" {
		t.Fatalf("no target set = %d %v", code, out)
	}
	if rig.called() != "" || none.called() != "" {
		t.Fatal("a refused request sent")
	}
	// the refusals did not consume the limit
	if code, _, _ := rig.post(`{"targets":["webhook"]}`); code != http.StatusOK {
		t.Fatalf("test after refusals = %d", code)
	}
}

func TestAdminAlertTestRestartPending(t *testing.T) {
	for key, target := range map[string]string{"ops.alert_webhook_url": "webhook", "monitor.ping_url": "ping", "monitor.fail_url": "fail"} {
		t.Run(key, func(t *testing.T) {
			rig := newAlertProbeRig(t, "webhook", "ping", "fail")
			rig.pending = []string{"node.name", key}
			code, out, _ := rig.post(`{"targets":["` + target + `"]}`)
			if code != http.StatusConflict || out["code"] != "ERR_ALERT_TEST_RESTART_PENDING" {
				t.Fatalf("named = %d %v", code, out)
			}
			if rig.called() != "" {
				t.Fatalf("a refused request sent %q", rig.called())
			}
			// an unrelated target is still tested while this one waits
			other := map[string]string{"webhook": "ping", "ping": "webhook", "fail": "ping"}[target]
			if code, _, _ := rig.post(`{"targets":["` + other + `"]}`); code != http.StatusOK {
				t.Fatalf("unrelated target = %d", code)
			}
		})
	}
	// With no body the pending check covers a target that is saved but not yet
	// running, so the answer is never a silently shorter list.
	rig := newAlertProbeRig(t, "ping")
	rig.pending = []string{"ops.alert_webhook_url"}
	if code, out, _ := rig.post(""); code != http.StatusConflict || out["code"] != "ERR_ALERT_TEST_RESTART_PENDING" {
		t.Fatalf("default = %d %v", code, out)
	}
	if rig.called() != "" {
		t.Fatalf("sent %q", rig.called())
	}
	// unrelated pending keys never block
	rig.pending = []string{"node.name"}
	if code, _, _ := rig.post(""); code != http.StatusOK {
		t.Fatalf("unrelated pending key = %d", code)
	}
}

// The webhook body carries the running label, so a saved but not yet applied
// ops.alert_label refuses any test that includes the webhook, and only that.
func TestAdminAlertTestRestartPendingLabel(t *testing.T) {
	rig := newAlertProbeRig(t, "webhook", "ping")
	rig.pending = []string{"ops.alert_label"}
	for name, body := range map[string]string{"named": `{"targets":["webhook"]}`, "both": `{"targets":["ping","webhook"]}`, "default": ""} {
		code, out, _ := rig.post(body)
		if code != http.StatusConflict || out["code"] != "ERR_ALERT_TEST_RESTART_PENDING" {
			t.Fatalf("%s = %d %v", name, code, out)
		}
	}
	if rig.called() != "" {
		t.Fatalf("a refused request sent %q", rig.called())
	}
	if code, _, _ := rig.post(`{"targets":["ping"]}`); code != http.StatusOK || rig.called() != "ping" {
		t.Fatalf("ping alone = %d, sent %q", code, rig.called())
	}
	rig.advance(time.Minute)
	rig.pending = nil
	if code, _, _ := rig.post(`{"targets":["webhook"]}`); code != http.StatusOK {
		t.Fatalf("no pending label = %d", code)
	}
}

func TestAdminAlertTestRateLimitIsOnePerMinuteSharedAndAdvertisesRetryAfter(t *testing.T) {
	rig := newAlertProbeRig(t, "webhook", "ping")
	if code, _, _ := rig.post(`{"targets":["webhook"]}`); code != http.StatusOK {
		t.Fatalf("first = %d", code)
	}
	rig.advance(20*time.Second + 500*time.Millisecond)
	code, out, header := rig.post(`{"targets":["ping"]}`) // another target, same limit
	if code != http.StatusTooManyRequests || out["code"] != "ERR_ALERT_TEST_RATE" {
		t.Fatalf("second = %d %v", code, out)
	}
	if got, err := strconv.Atoi(header.Get("Retry-After")); err != nil || got != 40 {
		t.Fatalf("Retry-After = %q", header.Get("Retry-After"))
	}
	if rig.called() != "webhook" {
		t.Fatalf("a limited request sent: %q", rig.called())
	}
	rig.advance(39*time.Second + 500*time.Millisecond) // the refused request did not push the window out
	if code, _, _ := rig.post(""); code != http.StatusOK {
		t.Fatalf("after the minute = %d", code)
	}
}

func TestAdminAlertTestIsOperatorOnly(t *testing.T) {
	rig := newAlertProbeRig(t, "webhook")
	for name, token := range map[string]string{"wrong token": "other", "no token": ""} {
		response := tokenAdminRequest(rig.srv, http.MethodPost, "/admin/alerts/test", token, "")
		if response.Code != http.StatusUnauthorized && response.Code != http.StatusForbidden {
			t.Errorf("%s = %d", name, response.Code)
		}
	}
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, _, nonOperator := newKeyWallet(t)
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, Admin: AdminConfig{
		AlertTest: AlertTestConfig{Webhook: func(context.Context) string { t.Error("sent for a non-operator"); return "" }},
	}})
	t.Cleanup(srv.Close)
	status, _ := directAdminFetch(t, directAdminClient(nonOperator, srv), http.MethodPost, "/admin/alerts/test", nil, nil)
	if status != http.StatusForbidden {
		t.Fatalf("non-operator BRC-31 = %d, want 403", status)
	}
	if rig.called() != "" {
		t.Fatalf("an unauthorised request sent %q", rig.called())
	}
	if _, deny := sidecarNotGrantable["POST /admin/alerts/test"]; !deny {
		t.Fatal("the route is grantable to a side-car")
	}
	if _, listed := brc31BodyRoutes["POST /admin/alerts/test"]; !listed {
		t.Fatal("the route is not in the BRC-31 body-route list")
	}
}

package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/stretchr/testify/require"
)

const (
	alertWirePing   = "https://monitor.test/ping/ping-token-sentinel"
	alertWireFail   = "https://monitor.test/fail/fail-token-sentinel"
	alertWireLabel  = "label-sentinel-7"
	alertWireConfig = "[ops]\nalert_webhook_url = '" + opsTestWebhook + "'\nalert_label = '" + alertWireLabel + "'\n" +
		"[monitor]\nping_url = '" + alertWirePing + "'\nfail_url = '" + alertWireFail + "'\n"
)

var alertWireSecrets = []string{"hook-token-sentinel", "ping-token-sentinel", "fail-token-sentinel", "relay.test", "monitor.test", alertWireLabel}

type alertWire struct {
	srv     *api.Server
	webhook *opsRecorder // the notifier's trusted client
	monitor *opsRecorder // the heartbeat's client
	healthy *bool
	mu      *sync.Mutex
	now     *time.Time
}

func (w *alertWire) advance(d time.Duration) {
	w.mu.Lock()
	*w.now = w.now.Add(d)
	w.mu.Unlock()
}

func newAlertWire(t *testing.T, ops string) *alertWire {
	t.Helper()
	wire := &alertWire{webhook: &opsRecorder{}, monitor: &opsRecorder{}, healthy: new(bool), mu: &sync.Mutex{},
		now: new(time.Time)}
	*wire.healthy, *wire.now = true, time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	netguard.SetRoundTripperForTest(t, wire.webhook)
	path, cfg := opsFixture(t, ops)
	rt := &nodeRuntime{cfg: cfg, configPath: path, goodNeighbour: goodneighbour.NewState(goodneighbour.Limits{}, nil),
		heartbeat: heartbeatDependencies{
			client:         &http.Client{Transport: wire.monitor},
			headersHealthy: func() bool { wire.mu.Lock(); defer wire.mu.Unlock(); return *wire.healthy },
			freeBytes:      func(string) (uint64, bool) { return 1 << 40, true },
		}}
	admin := rt.adminConfig()
	admin.Restart = nil
	admin.Now = func() time.Time { wire.mu.Lock(); defer wire.mu.Unlock(); return *wire.now }
	wire.srv = api.NewServer(api.ServerConfig{AuthToken: cfg.API.AuthToken, NodeName: cfg.Node.Name, Admin: admin,
		Traffic: api.TrafficConfig{Registry: counters.NewRegistry()}})
	t.Cleanup(wire.srv.Close)
	rt.srv = wire.srv
	return wire
}

func (w *alertWire) test(t *testing.T, body string) (int, string) {
	t.Helper()
	res := restartSettingsRequest(w.srv, http.MethodPost, "/admin/alerts/test", "token", body)
	for _, secret := range alertWireSecrets {
		require.NotContains(t, res.Body.String(), secret, "the test answer leaked %q", secret)
	}
	return res.Code, strings.TrimSpace(res.Body.String())
}

// A node that was only started sends no test, and its doctor rows are as before.
func TestAlertTestSendsNothingUntilAskedAndLeavesTheDoctorRowsAlone(t *testing.T) {
	wire := newAlertWire(t, alertWireConfig)
	rows := doctorOpsRows(t, wire.srv)
	require.Equal(t, map[string]any{"state": "ok"}, rows["ops.alert_webhook"]["fields"])
	for _, request := range wire.webhook.seen() { // the doctor's own outbound checks go through the same client
		require.NotContains(t, request, "relay.test", "a node that was only started sent to the webhook")
	}
	require.Empty(t, wire.monitor.seen())
}

func TestAlertTestRouteSendsThroughTheNodesOwnClients(t *testing.T) {
	wire := newAlertWire(t, alertWireConfig)
	code, body := wire.test(t, "")
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, `{"results":[{"target":"webhook","sent":true},{"target":"ping","sent":true}]}`, body)
	posts := wire.webhook.posts("relay.test")
	require.Len(t, posts, 1)
	require.Regexp(t, `^POST `+opsTestWebhook+` \{"node":"node-under-test","label":"`+alertWireLabel+
		`","row":"ops.alert_webhook","status":"ok","summary":"test alert","at":"[0-9T:Z-]+"\}$`, posts[0])
	require.Equal(t, []string{"GET " + alertWirePing + " "}, wire.monitor.seen())

	wire.advance(time.Minute)
	code, body = wire.test(t, `{"targets":["fail"]}`) // healthy: the fail URL, then one ping
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, `{"results":[{"target":"fail","sent":true}]}`, body)
	require.Equal(t, []string{"GET " + alertWirePing + " ", "GET " + alertWireFail + " ", "GET " + alertWirePing + " "}, wire.monitor.seen())

	wire.advance(time.Minute)
	*wire.healthy = false
	code, _ = wire.test(t, `{"targets":["fail"]}`) // unhealthy: the fail URL only
	require.Equal(t, http.StatusOK, code)
	require.Len(t, wire.monitor.seen(), 4)
	require.Equal(t, "GET "+alertWireFail+" ", wire.monitor.seen()[3])

	code, _ = wire.test(t, "") // inside the minute
	require.Equal(t, http.StatusTooManyRequests, code)
	require.Len(t, wire.webhook.posts("relay.test"), 1)
}

func TestAlertTestRefusesWhatIsNotSetOrNotYetRunning(t *testing.T) {
	wire := newAlertWire(t, "[ops]\nalert_webhook_url = '"+opsTestWebhook+"'\n")
	code, body := wire.test(t, `{"targets":["webhook","ping"]}`)
	require.Equal(t, http.StatusConflict, code)
	require.Contains(t, body, "ERR_ALERT_TEST_NOT_CONFIGURED")
	patch := restartSettingsRequest(wire.srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"ops.alert_webhook_url":"https://relay.test/hook/other-token"}}`)
	require.Equal(t, http.StatusOK, patch.Code, patch.Body.String())
	code, body = wire.test(t, "")
	require.Equal(t, http.StatusConflict, code)
	require.Contains(t, body, "ERR_ALERT_TEST_RESTART_PENDING")
	require.Empty(t, wire.webhook.posts("relay.test"), "a refused test must not send to the old URL")
}

// A failing receiver gives a fixed code in the answer and in the doctor row.
func TestAlertTestFailureSetsTheDoctorRowsLastError(t *testing.T) {
	wire := newAlertWire(t, alertWireConfig)
	netguard.SetRoundTripperForTest(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusInternalServerError, Header: make(http.Header), Body: http.NoBody}, nil
	}))
	code, body := wire.test(t, `{"targets":["webhook"]}`)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, `{"results":[{"target":"webhook","sent":false,"error":"status"}]}`, body)
	row := doctorOpsRows(t, wire.srv)["ops.alert_webhook"]
	require.Equal(t, map[string]any{"state": "failing", "last_error": "status"}, row["fields"])
	raw, _ := json.Marshal(row)
	for _, secret := range alertWireSecrets {
		require.NotContains(t, string(raw), secret)
	}
}

// posts are the recorded requests that name host: the doctor's own outbound
// checks share the recorder.
func (r *opsRecorder) posts(host string) []string {
	var out []string
	for _, request := range r.seen() {
		if strings.Contains(request, host) {
			out = append(out, request)
		}
	}
	return out
}

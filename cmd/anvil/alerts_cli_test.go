package main

import (
	"context"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type alertsCLIRig struct {
	configPath string
	mu         sync.Mutex
	now        time.Time
	answers    map[string]string
	delays     map[string]time.Duration
	called     []string
}

func newAlertsCLIRig(t *testing.T) *alertsCLIRig {
	t.Helper()
	const token = "alerts-cli-operator-token"
	rig := &alertsCLIRig{now: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), answers: map[string]string{}, delays: map[string]time.Duration{}}
	sender := func(target string) func(context.Context) string {
		return func(context.Context) string {
			rig.mu.Lock()
			delay := rig.delays[target]
			rig.mu.Unlock()
			time.Sleep(delay)
			rig.mu.Lock()
			defer rig.mu.Unlock()
			rig.called = append(rig.called, target)
			return rig.answers[target]
		}
	}
	nodeKey, _ := ec.NewPrivateKey()
	srv := api.NewServer(api.ServerConfig{
		AuthToken: token, IdentityPub: hex.EncodeToString(nodeKey.PubKey().Compressed()),
		Admin: api.AdminConfig{
			AlertTest: api.AlertTestConfig{Webhook: sender("webhook"), Ping: sender("ping"), Fail: sender("fail")},
			Now: func() time.Time {
				rig.mu.Lock()
				defer rig.mu.Unlock()
				return rig.now
			},
		},
	})
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	root := t.TempDir()
	rig.configPath = filepath.Join(root, "anvil.toml")
	config := "[node]\ndata_dir = \"" + filepath.Join(root, "data") + "\"\napi_listen = \"" + strings.TrimPrefix(ts.URL, "http://") + "\"\n" +
		"[api]\nauth_token = \"" + token + "\"\n[identity]\nwif = \"" + nodeKey.Wif() + "\"\n[bsv]\nnodes = []\n[arc]\nenabled = false\n"
	if err := os.WriteFile(rig.configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return rig
}

func (r *alertsCLIRig) run(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	stdout = captureStdout(t, func() {
		stderr, code = runCaptured(t, func() { cmdAlerts(append(args, "-config", r.configPath)) })
	})
	return stdout, stderr, code
}

func (r *alertsCLIRig) advance(d time.Duration) {
	r.mu.Lock()
	r.now = r.now.Add(d)
	r.mu.Unlock()
}

func (r *alertsCLIRig) calls() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.called, ",")
}

func TestAlertsTestCLIPrintsOneLinePerTargetAndExitsOneOnAFailure(t *testing.T) {
	rig := newAlertsCLIRig(t)

	stdout, stderr, code := rig.run(t, "test")
	if stdout != "webhook: sent\nping: sent\n" || code != -1 || stderr != "" || rig.calls() != "webhook,ping" {
		t.Fatalf("all sent: stdout=%q stderr=%q code=%d calls=%s", stdout, stderr, code, rig.calls())
	}

	rig.advance(time.Minute)
	rig.answers["ping"], rig.answers["fail"] = "timeout", "status"
	stdout, _, code = rig.run(t, "test", "-target", "fail", "-target", "ping,webhook,ping")
	if stdout != "webhook: sent\nping: failed (timeout)\nfail: failed (status)\n" || code != 1 {
		t.Fatalf("failures: stdout=%q code=%d", stdout, code)
	}
	if got := rig.calls(); got != "webhook,ping,webhook,ping,fail" {
		t.Fatalf("calls = %s", got)
	}

	rig.advance(time.Minute)
	stdout, _, code = rig.run(t, "test", "-target", "webhook", "-json")
	if code != -1 || !strings.Contains(stdout, `"target": "webhook"`) || !strings.Contains(stdout, `"sent": true`) {
		t.Fatalf("json: stdout=%q code=%d", stdout, code)
	}
}

func TestAlertsTestCLIReportsRefusalsAndUsage(t *testing.T) {
	rig := newAlertsCLIRig(t)
	if _, _, code := rig.run(t, "test"); code != -1 {
		t.Fatalf("first test exit = %d", code)
	}
	_, stderr, code := rig.run(t, "test") // inside the minute
	if code != 1 || !strings.Contains(stderr, "ERR_ALERT_TEST_RATE") || strings.Contains(stderr, "http") {
		t.Fatalf("rate refusal: stderr=%q code=%d", stderr, code)
	}
	if !strings.Contains(stderr, "retry after 60 s") { // the node's Retry-After, in seconds
		t.Fatalf("rate refusal does not say when to retry: %q", stderr)
	}
	rig.advance(time.Minute)
	if _, stderr, code := rig.run(t, "test", "-target", "email"); code != 1 || !strings.Contains(stderr, "ERR_ALERT_TEST_INVALID") {
		t.Fatalf("unknown target: stderr=%q code=%d", stderr, code)
	}
	for name, args := range map[string][]string{"none": {}, "unknown": {"nope"}, "extra": {"test", "extra"}, "bad flag": {"test", "-nope"}} {
		if _, _, err := runAlerts(append(args, "-config", rig.configPath)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// A receiver that hangs past the old 10 s CLI wait is reported by the node as
// a failed target; the CLI keeps waiting for that answer.
func TestAlertsTestCLIWaitsForASlowReceiver(t *testing.T) {
	rig := newAlertsCLIRig(t)
	rig.delays["webhook"], rig.answers["webhook"] = 10500*time.Millisecond, "timeout"
	stdout, stderr, code := rig.run(t, "test", "-target", "webhook")
	if stdout != "webhook: failed (timeout)\n" || code != 1 || strings.Contains(stderr, "did not answer") {
		t.Fatalf("slow receiver: stdout=%q stderr=%q code=%d", stdout, stderr, code)
	}
	if alertsCallTimeout < 10*time.Second+30*time.Second*3+10*time.Second {
		t.Fatalf("alertsCallTimeout %v is under the route's worst case", alertsCallTimeout)
	}
}

package opsalert

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func labelNotifier(t *testing.T, label string) (*Notifier, *fakeNetwork, *clock) {
	t.Helper()
	fake := install(t)
	clk := newClock()
	n := New(Config{WebhookURL: webhookURL, NodeName: "node-one", Label: label}, (&rowsSource{}).report, WithClock(clk.Now), WithLogf(func(string, ...any) {}))
	return n, fake, clk
}

func lastError(n *Notifier) any {
	rows := n.DoctorResults()
	if len(rows) != 1 {
		return "no row"
	}
	return rows[0].Fields["last_error"]
}

func TestSendTestPostsTheFixedBodyOnce(t *testing.T) {
	n, fake, _ := labelNotifier(t, "")
	if code := n.SendTest(context.Background()); code != "" {
		t.Fatalf("SendTest = %q", code)
	}
	const want = `{"node":"node-one","row":"ops.alert_webhook","status":"ok","summary":"test alert","at":"2026-12-22T10:00:00Z"}`
	seen := fake.seen()
	if len(seen) != 1 || seen[0].method != http.MethodPost || seen[0].url != webhookURL || seen[0].body != want {
		t.Fatalf("requests = %+v, want body %s", seen, want)
	}
	if lastError(n) != nil || n.DoctorResults()[0].Fields["state"] != doctor.OpsStateOK {
		t.Fatalf("row after a good test = %+v", n.DoctorResults())
	}
}

func TestTheLabelIsInTheBodyOnlyWhenSet(t *testing.T) {
	n, fake, _ := labelNotifier(t, "server-7")
	n.SendTest(context.Background())
	n.evaluate(context.Background(), []doctor.Result{row("wallet.balance", doctor.StatusWarn)})
	const test = `{"node":"node-one","label":"server-7","row":"ops.alert_webhook","status":"ok","summary":"test alert","at":"2026-12-22T10:00:00Z"}`
	const real = `{"node":"node-one","label":"server-7","row":"wallet.balance","status":"warn","summary":"check needs attention","at":"2026-12-22T10:00:00Z"}`
	seen := fake.seen()
	if len(seen) != 2 || seen[0].body != test || seen[1].body != real {
		t.Fatalf("bodies = %+v", seen)
	}
	// Unset: the real body is byte-identical to the one before the label existed.
	bare, bareFake, _ := labelNotifier(t, "")
	bare.evaluate(context.Background(), []doctor.Result{row("wallet.balance", doctor.StatusWarn)})
	const before = `{"node":"node-one","row":"wallet.balance","status":"warn","summary":"check needs attention","at":"2026-12-22T10:00:00Z"}`
	if got := bareFake.seen(); len(got) != 1 || got[0].body != before || strings.Contains(got[0].body, "label") {
		t.Fatalf("unset label body = %+v", got)
	}
}

func TestSendTestFailuresAreFixedCodesAndSetTheRowsLastError(t *testing.T) {
	for name, answer := range map[string]struct {
		do   func(*http.Request) (*http.Response, error)
		want string
	}{
		"receiver 500": {func(*http.Request) (*http.Response, error) {
			return reply(http.StatusInternalServerError, "boom secret.example"), nil
		}, "status"},
		"redirect": {func(*http.Request) (*http.Response, error) {
			response := reply(http.StatusFound, "")
			response.Header.Set("Location", "https://elsewhere.test/")
			return response, nil
		}, "status"},
		"timeout":   {func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }, "timeout"},
		"transport": {func(*http.Request) (*http.Response, error) { return nil, errors.New("dial secret.example: odd") }, "other"},
	} {
		t.Run(name, func(t *testing.T) {
			n, fake, _ := labelNotifier(t, "")
			fake.answer = answer.do
			code := n.SendTest(context.Background())
			if code != answer.want {
				t.Fatalf("SendTest = %q, want %q", code, answer.want)
			}
			if got := lastError(n); got != answer.want {
				t.Fatalf("last_error = %v, want %q", got, answer.want)
			}
			if len(fake.seen()) != 1 {
				t.Fatalf("a redirect was followed or retried: %+v", fake.seen())
			}
			row := n.DoctorResults()[0]
			if row.Status != doctor.StatusWarn || row.Fields["state"] != doctor.OpsStateFailing {
				t.Fatalf("row = %+v", row)
			}
			fake.answer = nil
			if code := n.SendTest(context.Background()); code != "" || lastError(n) != nil {
				t.Fatalf("a good test left %q / %v", code, lastError(n))
			}
		})
	}
}

// A test is outside the per-row limit and never disturbs a real alert that is
// still owed.
func TestSendTestIsOutsideTheRowLimitAndLeavesOwedAlertsAlone(t *testing.T) {
	n, fake, clk := labelNotifier(t, "")
	ctx := context.Background()
	fake.answer = func(*http.Request) (*http.Response, error) { return reply(http.StatusBadGateway, ""), nil }
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusFail)}) // a real POST that failed: owed
	fake.answer = nil
	if got := lastError(n); got != "status" {
		t.Fatalf("setup last_error = %v", got)
	}
	for i := 0; i < 3; i++ { // back to back, no interval between them
		if code := n.SendTest(ctx); code != "" {
			t.Fatalf("test %d = %q", i, code)
		}
	}
	if got := lastError(n); got != "status" {
		t.Fatalf("a good test cleared a real owed POST's error: %v", got)
	}
	if len(fake.seen()) != 4 {
		t.Fatalf("requests = %d, want 1 real + 3 tests", len(fake.seen()))
	}
	// The real alert is retried on its own schedule, as if no test had run.
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusFail)})
	if len(fake.seen()) != 4 {
		t.Fatalf("a test released the real row's rate limit: %d requests", len(fake.seen()))
	}
	clk.advance(AlertMinInterval)
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusFail)})
	got := fake.seen()
	if len(got) != 5 || !strings.Contains(got[4].body, `"row":"wallet.balance"`) {
		t.Fatalf("the owed alert was not retried: %+v", got)
	}
	if lastError(n) != nil {
		t.Fatalf("delivered, but last_error = %v", lastError(n))
	}
	// A failed test is shown even while a real failure is owed, and a later real
	// POST (newer than the test) supersedes it.
	fake.answer = func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }
	n.SendTest(ctx)
	if lastError(n) != "timeout" {
		t.Fatalf("last_error after a failed test = %v", lastError(n))
	}
	fake.answer = nil
	clk.advance(AlertMinInterval)
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusOK)})
	if lastError(n) != nil {
		t.Fatalf("a delivered real POST left the test failure: %v", lastError(n))
	}
}

func TestSendTestWithoutAWebhookSendsNothingAndAddsNoRow(t *testing.T) {
	fake := install(t)
	n := New(Config{}, (&rowsSource{}).report, WithLogf(func(string, ...any) {}))
	if code := n.SendTest(context.Background()); code == "" || len(fake.seen()) != 0 || len(n.DoctorResults()) != 0 {
		t.Fatalf("code=%q requests=%v rows=%v", code, fake.seen(), n.DoctorResults())
	}
}

func TestSendTestAnswersAreOnlyTheFixedCodes(t *testing.T) {
	fixed := map[string]bool{"": true, "canceled": true}
	for _, code := range doctor.OpsErrorCodes {
		fixed[code] = true
	}
	for _, err := range []error{context.DeadlineExceeded, errors.New("dial tcp 10.0.0.1:443: token-sentinel-hook"), context.Canceled} {
		if got := ResultCode(0, err); !fixed[got] || strings.Contains(got, "sentinel") {
			t.Fatalf("ResultCode(%v) = %q", err, got)
		}
	}
	for status, want := range map[int]string{200: "", 204: "", 299: "", 199: "status", 302: "status", 404: "status", 500: "status"} {
		if got := ResultCode(status, nil); got != want {
			t.Errorf("ResultCode(%d) = %q, want %q", status, got, want)
		}
	}
}

func TestNoTestRunsWithoutARequest(t *testing.T) {
	n, fake, _ := labelNotifier(t, "x")
	_ = n.DoctorResults()
	time.Sleep(10 * time.Millisecond)
	if len(fake.seen()) != 0 {
		t.Fatalf("a notifier that was only built sent %+v", fake.seen())
	}
}

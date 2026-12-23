package opsalert

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func webhookNotifier(t *testing.T, name string) (*Notifier, *fakeNetwork, *clock) {
	t.Helper()
	fake := install(t)
	clk := newClock()
	n := New(Config{WebhookURL: webhookURL, NodeName: name}, (&rowsSource{}).report, WithClock(clk.Now), WithLogf(func(string, ...any) {}))
	return n, fake, clk
}

func posted(t *testing.T, fake *fakeNetwork) []alertBody {
	t.Helper()
	var out []alertBody
	for _, request := range fake.seen() {
		if request.method != http.MethodPost || request.url != webhookURL {
			t.Fatalf("unexpected request %+v", request)
		}
		var body alertBody
		if err := json.Unmarshal([]byte(request.body), &body); err != nil {
			t.Fatalf("body %q: %v", request.body, err)
		}
		out = append(out, body)
	}
	return out
}

func TestGoldenBody(t *testing.T) {
	n, fake, _ := webhookNotifier(t, "node-one")
	n.evaluate(context.Background(), []doctor.Result{{ID: "wallet.balance", Status: doctor.StatusWarn, Summary: "check needs attention",
		Fields: map[string]any{"satoshis": 0, "host": "secret.example"}}})
	seen := fake.seen()
	if len(seen) != 1 {
		t.Fatalf("requests = %+v", seen)
	}
	const want = `{"node":"node-one","row":"wallet.balance","status":"warn","summary":"check needs attention","at":"2026-12-22T10:00:00Z"}`
	if seen[0].body != want {
		t.Fatalf("body\n got %s\nwant %s", seen[0].body, want)
	}
}

func TestGoldenBodyOmitsAnUnnamedNode(t *testing.T) {
	n, fake, _ := webhookNotifier(t, "")
	n.evaluate(context.Background(), []doctor.Result{row("headers.checkpoint", doctor.StatusFail)})
	const want = `{"row":"headers.checkpoint","status":"fail","summary":"check is failing","at":"2026-12-22T10:00:00Z"}`
	if got := fake.seen(); len(got) != 1 || got[0].body != want {
		t.Fatalf("requests = %+v, want body %s", got, want)
	}
}

func TestPostCarriesJSONContentTypeAndNoOtherData(t *testing.T) {
	n, fake, _ := webhookNotifier(t, "n")
	var contentType string
	fake.answer = func(req *http.Request) (*http.Response, error) {
		contentType = req.Header.Get("Content-Type")
		return reply(http.StatusNoContent, ""), nil
	}
	n.evaluate(context.Background(), []doctor.Result{row("a.b", doctor.StatusWarn)})
	if contentType != "application/json" {
		t.Fatalf("Content-Type = %q", contentType)
	}
	var generic map[string]any
	if err := json.Unmarshal([]byte(fake.seen()[0].body), &generic); err != nil || len(generic) != 5 {
		t.Fatalf("body has keys %v (%v)", generic, err)
	}
}

func TestBootRuleOnlyPostsForRowsAlreadyWarnOrFail(t *testing.T) {
	n, fake, _ := webhookNotifier(t, "n")
	n.evaluate(context.Background(), []doctor.Result{
		row("a.ok", doctor.StatusOK), row("b.warn", doctor.StatusWarn), row("c.fail", doctor.StatusFail),
		{ID: "d.skipped", Status: doctor.StatusSkipped, Code: doctor.CodeNotConfigured},
		{ID: "e.root", Status: doctor.StatusRootOnly},
	})
	got := posted(t, fake)
	if len(got) != 2 || got[0].Row != "b.warn" || got[0].Status != "warn" || got[1].Row != "c.fail" || got[1].Status != "fail" {
		t.Fatalf("boot posts = %+v", got)
	}
	n.evaluate(context.Background(), []doctor.Result{row("a.ok", doctor.StatusOK), row("b.warn", doctor.StatusWarn), row("c.fail", doctor.StatusFail)})
	if len(fake.seen()) != 2 {
		t.Fatalf("an unchanged row posted again: %+v", fake.seen())
	}
}

func TestTransitionsAndRecoveryPost(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "n")
	ctx := context.Background()
	steps := []struct {
		status doctor.Status
		posts  int
	}{
		{doctor.StatusOK, 0}, {doctor.StatusWarn, 1}, {doctor.StatusFail, 2}, {doctor.StatusOK, 3}, {doctor.StatusFail, 4}, {doctor.StatusWarn, 5},
	}
	var statuses []string
	for _, step := range steps {
		n.evaluate(ctx, []doctor.Result{row("wallet.balance", step.status)})
		if got := len(fake.seen()); got != step.posts {
			t.Fatalf("after %s: %d posts, want %d", step.status, got, step.posts)
		}
		clk.advance(AlertMinInterval)
	}
	for _, body := range posted(t, fake) {
		statuses = append(statuses, body.Status)
	}
	if strings.Join(statuses, ",") != "warn,fail,ok,fail,warn" {
		t.Fatalf("posted statuses = %v", statuses)
	}
}

func TestRateLimitFoldsChangesIntoTheNextAllowedPost(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "n")
	ctx := context.Background()
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusWarn)}) // posts warn
	clk.advance(time.Minute)
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusFail)})
	clk.advance(time.Minute)
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusOK)})
	clk.advance(AlertMinInterval - 2*time.Minute - time.Second)
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusOK)})
	if got := len(fake.seen()); got != 1 {
		t.Fatalf("%d posts inside the interval, want 1", got)
	}
	clk.advance(time.Second) // exactly the minimum interval since the first post
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusOK)})
	got := posted(t, fake)
	if len(got) != 2 || got[1].Status != "ok" {
		t.Fatalf("folded post = %+v, want one ok carrying the latest status", got)
	}
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusOK)})
	if len(fake.seen()) != 2 {
		t.Fatal("a delivered status posted again")
	}
}

func TestAChangeThatRevertsInsideTheIntervalPostsNothing(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "n")
	ctx := context.Background()
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusWarn)})
	clk.advance(time.Minute)
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusOK)})
	clk.advance(time.Minute)
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusWarn)})
	clk.advance(2 * AlertMinInterval)
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusWarn)})
	if got := len(fake.seen()); got != 1 {
		t.Fatalf("%d posts, want only the first", got)
	}
}

func TestTheLimitIsPerRow(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "n")
	ctx := context.Background()
	n.evaluate(ctx, []doctor.Result{row("a.one", doctor.StatusWarn)})
	clk.advance(time.Minute)
	n.evaluate(ctx, []doctor.Result{row("a.one", doctor.StatusFail), row("b.two", doctor.StatusWarn)})
	got := posted(t, fake)
	if len(got) != 2 || got[1].Row != "b.two" {
		t.Fatalf("posts = %+v: another row must not wait on a.one", got)
	}
}

func TestAFailedPostIsNotMarkedDeliveredAndWaitsOutTheInterval(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "n")
	ctx := context.Background()
	fake.answer = func(*http.Request) (*http.Response, error) { return reply(http.StatusBadGateway, ""), nil }
	rows := []doctor.Result{row("wallet.balance", doctor.StatusWarn)}
	n.evaluate(ctx, rows)
	clk.advance(time.Minute)
	n.evaluate(ctx, rows)
	if len(fake.seen()) != 1 {
		t.Fatalf("a failed post was retried inside the interval: %+v", fake.seen())
	}
	if got := n.DoctorResults()[0]; got.Fields["state"] != doctor.OpsStateFailing || got.Fields["last_error"] != "status" {
		t.Fatalf("webhook row = %+v", got)
	}
	fake.answer = nil
	clk.advance(AlertMinInterval)
	n.evaluate(ctx, rows)
	if len(fake.seen()) != 2 {
		t.Fatalf("the failed alert was not tried again after the interval: %+v", fake.seen())
	}
	if got := n.DoctorResults()[0]; got.Status != doctor.StatusOK || got.Fields["state"] != doctor.OpsStateOK {
		t.Fatalf("webhook row after recovery = %+v", got)
	}
}

func TestAnUnobservableRowIsNotARecovery(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "n")
	ctx := context.Background()
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusWarn), row("x.y", doctor.StatusOK)})
	clk.advance(2 * AlertMinInterval)
	// The row is in the collection but could not be observed this time.
	n.evaluate(ctx, []doctor.Result{{ID: "wallet.balance", Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable}, row("x.y", doctor.StatusOK)})
	n.evaluate(ctx, []doctor.Result{{ID: "wallet.balance", Status: doctor.StatusRootOnly}, row("x.y", doctor.StatusOK)})
	if len(fake.seen()) != 1 {
		t.Fatalf("an unobservable row sent a post: %+v", fake.seen())
	}
	n.evaluate(ctx, []doctor.Result{row("wallet.balance", doctor.StatusWarn), row("x.y", doctor.StatusOK)})
	if len(fake.seen()) != 1 {
		t.Fatalf("an unobservable pass changed what the operator was told: %+v", fake.seen())
	}
}

func TestOpsRowsNeverAlert(t *testing.T) {
	rows, ok := New(Config{}, func(context.Context) []doctor.Result {
		return []doctor.Result{row(doctor.OpsAlertWebhookID, doctor.StatusFail), row("x.y", doctor.StatusOK)}
	}).collect(context.Background())
	if !ok || len(rows) != 1 || rows[0].ID != "x.y" {
		t.Fatalf("collected rows = %+v", rows)
	}
}

func TestOneRowIDWithManyItemsPostsItsWorstStatus(t *testing.T) {
	n, fake, _ := webhookNotifier(t, "n")
	n.evaluate(context.Background(), []doctor.Result{
		{ID: "dns.resolution", Status: doctor.StatusOK, Summary: "fine", Fields: map[string]any{"host": "a.example"}},
		{ID: "dns.resolution", Status: doctor.StatusWarn, Summary: "worse", Fields: map[string]any{"host": "b.example"}},
	})
	got := posted(t, fake)
	if len(got) != 1 || got[0].Row != "dns.resolution" || got[0].Status != "warn" || got[0].Summary != "check needs attention" {
		t.Fatalf("posts = %+v", got)
	}
	if strings.Contains(fake.seen()[0].body, "example") {
		t.Fatalf("a host reached the body: %s", fake.seen()[0].body)
	}
}

func TestRedirectsAreNotFollowedAndResponsesAreBounded(t *testing.T) {
	n, fake, _ := webhookNotifier(t, "n")
	fake.answer = func(*http.Request) (*http.Response, error) {
		response := reply(http.StatusFound, "")
		response.Header.Set("Location", "https://elsewhere.test/")
		return response, nil
	}
	n.evaluate(context.Background(), []doctor.Result{row("a.b", doctor.StatusWarn)})
	if len(fake.seen()) != 1 || n.DoctorResults()[0].Fields["last_error"] != "status" {
		t.Fatalf("a redirect was followed or accepted: %+v %+v", fake.seen(), n.DoctorResults())
	}
	counted := &countingBody{}
	fake.answer = func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: counted}, nil
	}
	if code := n.send(context.Background(), http.MethodPost, webhookURL, nil); code != "" {
		t.Fatalf("send = %q", code)
	}
	if counted.read > MaxResponseBytes {
		t.Fatalf("read %d response bytes, bound is %d", counted.read, MaxResponseBytes)
	}
	if counted.read == 0 || !counted.closed {
		t.Fatalf("response not drained and closed: %+v", counted)
	}
}

type countingBody struct {
	read   int
	closed bool
}

func (c *countingBody) Read(p []byte) (int, error) {
	c.read += len(p)
	return len(p), nil
}

func (c *countingBody) Close() error { c.closed = true; return nil }

var _ io.ReadCloser = (*countingBody)(nil)

func TestRunEvaluatesOnItsOwnTimer(t *testing.T) {
	fake := install(t)
	source := &rowsSource{}
	source.set(row("wallet.balance", doctor.StatusWarn))
	n := New(Config{WebhookURL: webhookURL, EvalInterval: 10 * time.Millisecond}, source.report, WithLogf(func(string, ...any) {}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.Run(ctx); close(done) }()
	waitFor(t, "the boot post", func() bool { return len(fake.seen()) == 1 })
	time.Sleep(60 * time.Millisecond)
	source.set(row("wallet.balance", doctor.StatusOK))
	time.Sleep(60 * time.Millisecond)
	cancel()
	<-done
	if got := len(fake.seen()); got != 1 {
		t.Fatalf("%d posts: the recovery must wait out the minimum interval", got)
	}
}

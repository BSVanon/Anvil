package opsalert

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// An Optional doctor row is left out of the collection once it resolves, so a
// row that leaves the report has recovered. This is the review's repro.
func TestARowThatLeavesTheReportRecoversAndTheNextIncidentPostsAgain(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "n")
	ctx := context.Background()
	other := row("config.load", doctor.StatusOK)
	n.evaluate(ctx, []doctor.Result{other, row("wallet.nodepost", doctor.StatusFail)})
	if got := posted(t, fake); len(got) != 1 || got[0].Status != "fail" {
		t.Fatalf("first incident = %+v", got)
	}
	clk.advance(time.Minute)
	n.evaluate(ctx, []doctor.Result{other}) // resolved, but inside the rate limit
	if len(fake.seen()) != 1 {
		t.Fatalf("the recovery beat the rate limit: %+v", fake.seen())
	}
	clk.advance(AlertMinInterval)
	n.evaluate(ctx, []doctor.Result{other})
	got := posted(t, fake)
	if len(got) != 2 || got[1].Row != "wallet.nodepost" || got[1].Status != "ok" {
		t.Fatalf("the recovery was not posted: %+v", got)
	}
	n.evaluate(ctx, []doctor.Result{other})
	if len(fake.seen()) != 2 {
		t.Fatalf("a delivered recovery posted again: %+v", fake.seen())
	}
	clk.advance(AlertMinInterval)
	n.evaluate(ctx, []doctor.Result{other, row("wallet.nodepost", doctor.StatusFail)})
	got = posted(t, fake)
	if len(got) != 3 || got[2].Status != "fail" {
		t.Fatalf("the next incident was muted: %+v", got)
	}
}

func TestAFailedRecoveryPostIsTriedAgainWhileTheRowStaysAbsent(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "n")
	ctx := context.Background()
	other := row("config.load", doctor.StatusOK)
	n.evaluate(ctx, []doctor.Result{other, row("wallet.nodepost", doctor.StatusWarn)})
	clk.advance(AlertMinInterval)
	fake.answer = func(*http.Request) (*http.Response, error) { return reply(http.StatusBadGateway, ""), nil }
	n.evaluate(ctx, []doctor.Result{other})
	fake.answer = nil
	clk.advance(AlertMinInterval)
	n.evaluate(ctx, []doctor.Result{other})
	got := posted(t, fake)
	if len(got) != 3 || got[2].Status != "ok" {
		t.Fatalf("posts = %+v", got)
	}
}

// A collection that did not finish says nothing about any row.
func TestACollectionThatDidNotCompleteChangesNothing(t *testing.T) {
	fake := install(t)
	clk := newClock()
	source := &rowsSource{}
	n := New(Config{WebhookURL: webhookURL}, source.report, WithClock(clk.Now), WithLogf(func(string, ...any) {}))
	ctx := context.Background()
	other := row("config.load", doctor.StatusOK)
	source.set(other, row("wallet.nodepost", doctor.StatusFail))
	n.webhookOnce(ctx)
	if len(fake.seen()) != 1 {
		t.Fatalf("setup post = %+v", fake.seen())
	}
	clk.advance(2 * AlertMinInterval)

	source.set() // an empty result: the collection failed
	n.webhookOnce(ctx)
	n.evaluate(ctx, nil)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	source.set(other)
	n.webhookOnce(cancelled) // a cancelled context
	panicking := New(Config{WebhookURL: webhookURL}, func(context.Context) []doctor.Result { panic("collection blew up") })
	panicking.webhookOnce(ctx) // a panic
	if len(fake.seen()) != 1 {
		t.Fatalf("an incomplete collection posted: %+v", fake.seen())
	}
	n.webhookOnce(ctx) // a completed collection without the row: recovered
	if got := posted(t, fake); len(got) != 2 || got[1].Status != "ok" {
		t.Fatalf("posts = %+v", got)
	}
}

// The body's summary is fixed text: a row's own summary can carry a txid, an
// outpoint, a topic or a host.
func TestTheBodySummaryIsFixedTextNeverARowSummary(t *testing.T) {
	const txid = "aa11bb22cc33dd44ee55ff66aa11bb22cc33dd44ee55ff66aa11bb22cc33dd44"
	n, fake, _ := webhookNotifier(t, "n")
	n.evaluate(context.Background(), []doctor.Result{{
		ID: "wallet.nodepost", Status: doctor.StatusWarn, Code: "advert_pending",
		Summary: "advert pending for tm_secret_topic, txid " + txid + ", coin " + txid + ".0 after 7 blocks",
		Fields:  map[string]any{"topic": "tm_secret_topic", "txid": txid},
	}, row("overlay.declared_quota", doctor.StatusFail)})
	for _, request := range fake.seen() {
		for _, leak := range []string{txid, "tm_secret_topic", "coin", "blocks", "advert pending"} {
			if strings.Contains(request.body, leak) {
				t.Fatalf("the body carries %q: %s", leak, request.body)
			}
		}
	}
	got := posted(t, fake)
	if len(got) != 2 || got[0].Summary != "check is failing" || got[1].Summary != "check needs attention" {
		t.Fatalf("posts = %+v", got)
	}
	n2, fake2, clk := webhookNotifier(t, "n")
	n2.evaluate(context.Background(), []doctor.Result{row("a.b", doctor.StatusWarn)})
	clk.advance(AlertMinInterval)
	n2.evaluate(context.Background(), []doctor.Result{row("a.b", doctor.StatusOK)})
	if got := posted(t, fake2); got[1].Summary != "check is back to normal" {
		t.Fatalf("recovery summary = %q", got[1].Summary)
	}
}

// One row's failed delivery stays visible while another row's POST succeeds.
func TestTheRowIsFailingWhileAnyRowsDeliveryFailed(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "n")
	ctx := context.Background()
	fake.answer = func(req *http.Request) (*http.Response, error) {
		seen := fake.seen() // the network has already recorded this request's body
		if strings.Contains(seen[len(seen)-1].body, `"row":"a.one"`) {
			return reply(http.StatusBadGateway, ""), nil
		}
		return reply(http.StatusOK, ""), nil
	}
	rows := []doctor.Result{row("a.one", doctor.StatusWarn), row("b.two", doctor.StatusWarn)}
	n.evaluate(ctx, rows)
	if len(fake.seen()) != 2 {
		t.Fatalf("posts = %+v", fake.seen())
	}
	if got := n.DoctorResults()[0]; got.Status != doctor.StatusWarn || got.Fields["state"] != doctor.OpsStateFailing || got.Fields["last_error"] != "status" {
		t.Fatalf("row A failed and row B succeeded, yet the webhook row = %+v", got)
	}
	fake.answer = nil
	clk.advance(AlertMinInterval)
	n.evaluate(ctx, rows)
	if got := n.DoctorResults()[0]; got.Status != doctor.StatusOK || got.Fields["state"] != doctor.OpsStateOK {
		t.Fatalf("every notification is delivered, yet the webhook row = %+v", got)
	}
}

func TestAFailedDeliveryForARowThatNoLongerNeedsOneIsNotPending(t *testing.T) {
	n, fake, clk := webhookNotifier(t, "n")
	ctx := context.Background()
	fake.answer = func(*http.Request) (*http.Response, error) { return reply(http.StatusBadGateway, ""), nil }
	n.evaluate(ctx, []doctor.Result{row("a.one", doctor.StatusWarn), row("b.two", doctor.StatusOK)})
	if n.DoctorResults()[0].Fields["state"] != doctor.OpsStateFailing {
		t.Fatal("the failed delivery is not reported")
	}
	clk.advance(time.Minute)
	n.evaluate(ctx, []doctor.Result{row("a.one", doctor.StatusOK), row("b.two", doctor.StatusOK)}) // back to what the operator last had
	if n.DoctorResults()[0].Fields["state"] != doctor.OpsStateOK {
		t.Fatalf("a delivery nothing waits on still reads failing: %+v", n.DoctorResults()[0])
	}
}

// A pass runs the whole doctor collection, so by default it runs no oftener
// than a row may post, with only the first pass sooner.
func TestPassesAreNoOftenerThanTheMinimumPostInterval(t *testing.T) {
	n := New(Config{WebhookURL: webhookURL}, (&rowsSource{}).report)
	if n.cfg.EvalInterval != AlertMinInterval || min(n.cfg.EvalInterval, BootEvalDelay) != BootEvalDelay {
		t.Fatalf("eval interval %v, boot delay %v", n.cfg.EvalInterval, BootEvalDelay)
	}
}

// Intervals are compared with the monotonic reading, so a wall-clock step
// cannot hold a row.
func TestAttemptTimesKeepTheMonotonicReading(t *testing.T) {
	fake := install(t)
	_ = fake
	n := New(Config{WebhookURL: webhookURL}, (&rowsSource{}).report, WithLogf(func(string, ...any) {}))
	n.evaluate(context.Background(), []doctor.Result{row("a.b", doctor.StatusWarn)})
	if at := n.rows["a.b"].lastAttempt; !strings.Contains(at.String(), "m=") {
		t.Fatalf("the attempt time lost its monotonic reading: %s", at)
	}
}

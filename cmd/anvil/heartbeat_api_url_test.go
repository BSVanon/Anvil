package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const apiURLTestIdentity = "02aabbcc"

type apiURLFakeWaiter struct {
	requested chan time.Duration
	advance   chan struct{}
}

func newAPIURLFakeWaiter() *apiURLFakeWaiter {
	return &apiURLFakeWaiter{
		requested: make(chan time.Duration, 1),
		advance:   make(chan struct{}),
	}
}

func (f *apiURLFakeWaiter) wait(ctx context.Context, interval time.Duration) bool {
	select {
	case f.requested <- interval:
	case <-ctx.Done():
		return false
	}
	select {
	case <-f.advance:
		return true
	case <-ctx.Done():
		return false
	}
}

func (f *apiURLFakeWaiter) expect(t *testing.T, want time.Duration) {
	t.Helper()
	if got := <-f.requested; got != want {
		t.Fatalf("wait interval %s, want %s", got, want)
	}
}

func startWithAPIURLFakeWaiter(t *testing.T, h *heartbeatAPIURL, waiter *apiURLFakeWaiter) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	h.waitFor = waiter.wait
	ctx, cancel := context.WithCancel(context.Background())
	done := h.Start(ctx, nil)
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return cancel, done
}

func healthHandler(healthy *atomic.Bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		statusHandler(apiURLTestIdentity)(w, r)
	}
}

func apiURLTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func statusHandler(identity string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"identity_key":"` + identity + `"}`))
	}
}

func checkedAPIURL(t *testing.T, srv *httptest.Server, publicURL string, open bool) string {
	t.Helper()
	h := newHeartbeatAPIURL(publicURL, apiURLTestIdentity, func() bool { return open }, srv.Client())
	var logs []string
	h.logf = func(format string, args ...any) { logs = append(logs, format) }
	h.Check(context.Background())
	h.Check(context.Background()) // unchanged result logs once
	if len(logs) != 1 {
		t.Fatalf("state change logged %d times, want 1", len(logs))
	}
	return h.Fn()()
}

func TestHeartbeatAPIURLPublishesWhenAllHold(t *testing.T) {
	srv := apiURLTestServer(t, statusHandler(apiURLTestIdentity))
	if got := checkedAPIURL(t, srv, srv.URL+"/", true); got != srv.URL {
		t.Fatalf("got %q want %q", got, srv.URL)
	}
}

func TestHeartbeatAPIURLRefusals(t *testing.T) {
	good := apiURLTestServer(t, statusHandler(apiURLTestIdentity))
	cases := map[string]string{
		"http scheme":  strings.Replace(good.URL, "https://", "http://", 1),
		"empty":        "",
		"query":        good.URL + "?x=1",
		"fragment":     good.URL + "#f",
		"userinfo":     strings.Replace(good.URL, "https://", "https://u:p@", 1),
		"over 512":     good.URL + "/" + strings.Repeat("a", 512),
		"no host":      "https://",
		"empty scheme": "node.example",
	}
	for name, publicURL := range cases {
		h := newHeartbeatAPIURL(publicURL, apiURLTestIdentity, func() bool { return true }, good.Client())
		h.Check(context.Background())
		if got := h.Fn()(); got != "" {
			t.Errorf("%s: published %q", name, got)
		}
	}
	// Unlisted or allowed_peers: PublishTopology is false.
	if got := checkedAPIURL(t, good, good.URL, false); got != "" {
		t.Errorf("closed topology published %q", got)
	}
}

func TestHeartbeatAPIURLSelfCheckFailures(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"other identity": statusHandler("02ffffff"),
		"non-200": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"identity_key":"`+apiURLTestIdentity+`"}`, http.StatusServiceUnavailable)
		},
		"oversized": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"identity_key":"` + apiURLTestIdentity + `","pad":"` + strings.Repeat("x", apiURLCheckMaxBody) + `"}`))
		},
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				statusHandler(apiURLTestIdentity)(w, r)
				return
			}
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		},
		"not json": func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("nope")) },
	}
	for name, handler := range cases {
		srv := apiURLTestServer(t, handler)
		if got := checkedAPIURL(t, srv, srv.URL, true); got != "" {
			t.Errorf("%s: published %q", name, got)
		}
	}
}

func TestHeartbeatAPIURLRecoversAndFollowsTopologyAtCallTime(t *testing.T) {
	healthy := false
	srv := apiURLTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !healthy {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		statusHandler(apiURLTestIdentity)(w, r)
	})
	open := true
	h := newHeartbeatAPIURL(srv.URL, apiURLTestIdentity, func() bool { return open }, srv.Client())
	h.logf = func(string, ...any) {}
	h.Check(context.Background())
	if h.Fn()() != "" {
		t.Fatal("published while failing")
	}
	healthy = true
	h.Check(context.Background())
	if h.Fn()() != srv.URL {
		t.Fatal("did not recover after a passing check")
	}
	open = false
	if h.Fn()() != "" {
		t.Fatal("kept publishing after topology closed")
	}
}

func TestHeartbeatAPIURLStartChecksOnTick(t *testing.T) {
	srv := apiURLTestServer(t, statusHandler(apiURLTestIdentity))
	h := newHeartbeatAPIURL(srv.URL, apiURLTestIdentity, func() bool { return true }, srv.Client())
	h.logf = func(string, ...any) {}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tick := make(chan time.Time)
	h.Start(ctx, tick)
	tick <- time.Now() // accepted only after the startup check finished
	tick <- time.Now() // accepted only after the tick check finished
	if h.Fn()() != srv.URL {
		t.Fatal("not published after checks")
	}
}

func TestHeartbeatAPIURLStartRetriesFailureAfter15Seconds(t *testing.T) {
	var healthy atomic.Bool
	srv := apiURLTestServer(t, healthHandler(&healthy))
	h := newHeartbeatAPIURL(srv.URL, apiURLTestIdentity, func() bool { return true }, srv.Client())
	h.logf = func(string, ...any) {}
	waiter := newAPIURLFakeWaiter()
	_, _ = startWithAPIURLFakeWaiter(t, h, waiter)

	waiter.expect(t, 15*time.Second)
	healthy.Store(true)
	waiter.advance <- struct{}{}
	waiter.expect(t, apiURLCheckInterval)
	if got := h.Fn()(); got != srv.URL {
		t.Fatalf("published url %q, want %q after retry", got, srv.URL)
	}
}

func TestHeartbeatAPIURLStartBacksOffRepeatedFailures(t *testing.T) {
	var healthy atomic.Bool
	srv := apiURLTestServer(t, healthHandler(&healthy))
	h := newHeartbeatAPIURL(srv.URL, apiURLTestIdentity, func() bool { return true }, srv.Client())
	h.logf = func(string, ...any) {}
	waiter := newAPIURLFakeWaiter()
	_, _ = startWithAPIURLFakeWaiter(t, h, waiter)

	for _, want := range []time.Duration{
		15 * time.Second,
		30 * time.Second,
		time.Minute,
		2 * time.Minute,
		5 * time.Minute,
		5 * time.Minute,
	} {
		waiter.expect(t, want)
		waiter.advance <- struct{}{}
	}
}

func TestHeartbeatAPIURLStartResetsRetryScheduleAfterPass(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	srv := apiURLTestServer(t, healthHandler(&healthy))
	h := newHeartbeatAPIURL(srv.URL, apiURLTestIdentity, func() bool { return true }, srv.Client())
	h.logf = func(string, ...any) {}
	waiter := newAPIURLFakeWaiter()
	_, _ = startWithAPIURLFakeWaiter(t, h, waiter)

	waiter.expect(t, apiURLCheckInterval)
	healthy.Store(false)
	waiter.advance <- struct{}{}
	waiter.expect(t, 15*time.Second)
}

func TestHeartbeatAPIURLStartLogsOnlyStateChanges(t *testing.T) {
	var healthy atomic.Bool
	srv := apiURLTestServer(t, healthHandler(&healthy))
	h := newHeartbeatAPIURL(srv.URL, apiURLTestIdentity, func() bool { return true }, srv.Client())
	var logs []string
	h.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	waiter := newAPIURLFakeWaiter()
	_, _ = startWithAPIURLFakeWaiter(t, h, waiter)

	waiter.expect(t, 15*time.Second)
	waiter.advance <- struct{}{}
	waiter.expect(t, 30*time.Second)
	healthy.Store(true)
	waiter.advance <- struct{}{}
	waiter.expect(t, apiURLCheckInterval)
	if len(logs) != 2 {
		t.Fatalf("log lines %d, want 2: %q", len(logs), logs)
	}
	if !strings.Contains(logs[0], "failed") || !strings.Contains(logs[1], "passed") {
		t.Fatalf("logs %q, want one failed then one passed line", logs)
	}
}

func TestHeartbeatAPIURLStartStopsOnContextCancellation(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	srv := apiURLTestServer(t, healthHandler(&healthy))
	h := newHeartbeatAPIURL(srv.URL, apiURLTestIdentity, func() bool { return true }, srv.Client())
	h.logf = func(string, ...any) {}
	waiter := newAPIURLFakeWaiter()
	cancel, done := startWithAPIURLFakeWaiter(t, h, waiter)

	waiter.expect(t, apiURLCheckInterval)
	cancel()
	<-done
}

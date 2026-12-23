package opsalert

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// Distinctive token path pieces: they must appear nowhere but in the request.
const (
	webhookURL = "https://relay.test/hook/token-sentinel-hook"
)

type recorded struct {
	method string
	url    string
	body   string
}

// fakeNetwork answers every Trusted client request of the test, recording each.
type fakeNetwork struct {
	mu       sync.Mutex
	requests []recorded
	answer   func(*http.Request) (*http.Response, error)
}

func (f *fakeNetwork) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	if req.Body != nil {
		raw, _ := io.ReadAll(req.Body)
		body = string(raw)
	}
	f.mu.Lock()
	f.requests = append(f.requests, recorded{method: req.Method, url: req.URL.String(), body: body})
	f.mu.Unlock()
	if f.answer != nil {
		return f.answer(req)
	}
	return reply(http.StatusOK, ""), nil
}

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func (f *fakeNetwork) seen() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.requests...)
}

func install(t *testing.T) *fakeNetwork {
	t.Helper()
	fake := &fakeNetwork{}
	netguard.SetRoundTripperForTest(t, fake)
	return fake
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func row(id string, status doctor.Status) doctor.Result {
	return doctor.Result{ID: id, Status: status, Summary: "check " + string(status)}
}

// rowsSource is a mutable doctor report.
type rowsSource struct {
	mu   sync.Mutex
	rows []doctor.Result
}

func (r *rowsSource) set(rows ...doctor.Result) {
	r.mu.Lock()
	r.rows = rows
	r.mu.Unlock()
}

func (r *rowsSource) report(context.Context) []doctor.Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]doctor.Result(nil), r.rows...)
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

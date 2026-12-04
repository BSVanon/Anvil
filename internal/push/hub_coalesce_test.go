package push

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

// gatedTransport answers each request only after the test lets it through.
type gatedTransport struct {
	gate chan struct{}
	mu   sync.Mutex
	seen int
}

func (g *gatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	g.mu.Lock()
	g.seen++
	g.mu.Unlock()
	select {
	case <-g.gate:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
}

func (g *gatedTransport) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.seen
}

// A device has at most one push queued or in flight: arrivals while one is in
// flight add none to the queue, and share the one that follows the window.
func TestArrivalsWhileAPushIsInFlightQueueNoSecondPush(t *testing.T) {
	g := &gatedTransport{gate: make(chan struct{})}
	s := openTestStore(t, Limits{})
	window := 200 * time.Millisecond
	h := NewHub(s, Options{Window: window, Client: &http.Client{Transport: g}})
	t.Cleanup(func() { _ = h.Close() })
	putDirect(s, "one", "https://push.example.net/one")

	h.MessageBoxArrival(testOwner, "inbox")
	deadline := time.Now().Add(2 * time.Second)
	for g.count() < 1 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if g.count() != 1 {
		t.Fatalf("pushes in flight = %d, want 1", g.count())
	}
	for i := 0; i < 20; i++ {
		h.MessageBoxArrival(testOwner, "inbox")
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(h.jobs); n != 0 {
		t.Fatalf("%d pushes queued behind the one in flight, want 0", n)
	}
	// Let the first through, and watch past the window's end: one trailing
	// push for the 20 arrivals, then none.
	g.gate <- struct{}{}
	time.Sleep(window / 4)
	if g.count() != 1 {
		t.Fatalf("a second push left inside the window: %d", g.count())
	}
	deadline = time.Now().Add(2 * time.Second)
	for g.count() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if g.count() != 2 {
		t.Fatalf("no trailing push at the window's end: %d", g.count())
	}
	close(g.gate)
	time.Sleep(2 * window)
	if g.count() != 2 {
		t.Fatalf("pushes after the trailing one = %d, want none", g.count()-2)
	}
}

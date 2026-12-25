package push

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

// blockingTransport holds every request to block until release is closed and
// answers the rest at once; it records each URL it saw.
type blockingTransport struct {
	block   string
	release chan struct{}
	mu      sync.Mutex
	urls    []string
}

func (b *blockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	b.mu.Lock()
	b.urls = append(b.urls, req.URL.String())
	b.mu.Unlock()
	if req.URL.String() == b.block {
		select {
		case <-b.release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
}

func (b *blockingTransport) count(url string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, u := range b.urls {
		if u == url {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// A trailing wake-up still queued when the device re-registers, after an
// arrival has already pushed the new registration at once, is not sent to the
// new registration a second time: the device gets at most one push in the
// window.
func TestQueuedWakeUpAfterReregistrationIsNotSentTwice(t *testing.T) {
	const (
		oldURL   = "https://push.example.net/old"
		newURL   = "https://push.example.net/new"
		blockURL = "https://push.example.net/block"
	)
	tr := &blockingTransport{block: blockURL, release: make(chan struct{})}
	s := openTestStore(t, Limits{})
	window := 200 * time.Millisecond
	h := NewHub(s, Options{Window: window, Workers: 1, Client: &http.Client{Transport: tr}})
	t.Cleanup(func() { _ = h.Close() })
	if err := s.Put(testSub("one", oldURL)); err != nil {
		t.Fatal(err)
	}
	blocker := testSub("blocker", blockURL)
	blocker.Scope.Name = "other"
	if err := s.Put(blocker); err != nil {
		t.Fatal(err)
	}

	h.MessageBoxArrival(testOwner, "inbox")
	waitFor(t, "the first wake-up", func() bool { return tr.count(oldURL) == 1 })
	// A second arrival inside the window schedules the trailing wake-up.
	h.MessageBoxArrival(testOwner, "inbox")
	// Hold the only worker, so the trailing wake-up waits in the queue.
	h.MessageBoxArrival(testOwner, "other")
	waitFor(t, "the blocking push", func() bool { return tr.count(blockURL) == 1 })
	waitFor(t, "the trailing wake-up to queue", func() bool { return len(h.jobs) == 1 })

	// The device re-registers, and a new arrival pushes it at once.
	if err := s.Put(testSub("one", newURL)); err != nil {
		t.Fatal(err)
	}
	h.MessageBoxArrival(testOwner, "inbox")
	waitFor(t, "the new registration's wake-up to queue", func() bool { return len(h.jobs) == 2 })

	close(tr.release)
	waitFor(t, "a wake-up at the new registration", func() bool { return tr.count(newURL) >= 1 })
	time.Sleep(window / 2)
	if n := tr.count(newURL); n != 1 {
		t.Fatalf("wake-ups to the new registration in one window = %d, want 1", n)
	}
	if n := tr.count(oldURL); n != 1 {
		t.Fatalf("wake-ups to the old registration = %d, want 1", n)
	}
}

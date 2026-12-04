package push

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// tarpit is a push service that accepts a request and never answers it until
// release is closed.
type tarpit struct {
	srv     *httptest.Server
	release chan struct{}
	once    sync.Once
}

func newTarpit(t *testing.T) *tarpit {
	t.Helper()
	p := &tarpit{release: make(chan struct{})}
	p.srv = httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-p.release
	}))
	t.Cleanup(func() { p.open(); p.srv.Close() })
	return p
}

func (p *tarpit) open() { p.once.Do(func() { close(p.release) }) }

// putDirect stores a subscription without the registration check, as an older
// file or a name that later changes address would.
func putDirect(s *Store, device, endpoint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.insertLocked(&Subscription{Owner: testOwner, DeviceID: device, Endpoint: endpoint,
		Scope: Scope{Kind: ScopeMessageBox, Name: "inbox"}}, 0, false)
}

func TestCloseIsBoundedWithTarpitEndpointsAndAFullQueue(t *testing.T) {
	tp := newTarpit(t)
	s := openTestStore(t, Limits{MaxPerOwner: 100})
	h := NewHub(s, Options{
		Window: time.Hour, Workers: 2, Queue: 8, PushTimeout: time.Minute,
		Client: tp.srv.Client(),
	})
	for i := 0; i < 40; i++ {
		putDirect(s, fmt.Sprintf("d%d", i), tp.srv.URL+"/x")
	}
	shedBefore := counterTotal(t, "push_shed")
	h.MessageBoxArrival(testOwner, "inbox")
	// Wait until both workers are stuck in a push and the queue is full.
	deadline := time.Now().Add(3 * time.Second)
	for len(h.jobs) < 8 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(h.jobs) < 8 {
		t.Fatalf("queue holds %d pushes, want it full", len(h.jobs))
	}
	start := time.Now()
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("Close took %s, want at most 3s", took)
	}
	if counterTotal(t, "push_shed") <= shedBefore {
		t.Fatal("queued pushes dropped at close were not counted as shed")
	}
}

func TestFlushStopsAtItsDeadline(t *testing.T) {
	s := openTestStore(t, Limits{})
	putDirect(s, "one", "https://push.example.net/one")
	s.markUsed(s.subs[testOwner]["one"].sub, time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.FlushContext(ctx); err == nil {
		t.Fatal("a flush past its deadline wrote anyway")
	}
	if !s.subs[testOwner]["one"].dirty {
		t.Fatal("the unwritten time was marked written")
	}
}

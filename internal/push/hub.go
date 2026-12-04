package push

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
)

// Every push counter is operator-only: on a node with one push user, a
// public count would show when that user gets messages.
var (
	pushesSent = counters.Register(counters.Spec{
		Name: "push_sent",
		Help: "contentless web pushes accepted by a push service (operator only)",
	})
	pushesFailed = counters.Register(counters.Spec{
		Name: "push_failed",
		Help: "web pushes that failed or were refused, any reason (operator only)",
	})
	pushesDropped = counters.Register(counters.Spec{
		Name: "push_subscriptions_dropped",
		Help: "web push subscriptions removed because the push service said they are gone (operator only)",
	})
	pushesShed = counters.Register(counters.Spec{
		Name: "push_shed",
		Help: "web pushes or arrivals not handled because a queue was full or the hub was closing (operator only)",
	})
	pushesUnreadable = counters.Register(counters.Spec{
		Name: "push_subscriptions_unreadable",
		Help: "web push subscription files skipped at load because they could not be read (operator only)",
	})
)

// Defaults for Options.
const (
	DefaultWindow      = 30 * time.Second
	DefaultPushTimeout = 10 * time.Second
	defaultWorkers     = 8
	defaultQueue       = 1024
	defaultArrivals    = 4096

	// closeWaitBudget bounds how long Close waits for the workers, and
	// flushBudget how long it spends writing last-used times: Close returns
	// within their sum (3 seconds) whatever is queued.
	closeWaitBudget = 1 * time.Second
	flushBudget     = 2 * time.Second
)

// Options configure a Hub. The zero value is usable.
type Options struct {
	// Window is the coalescing window: a device gets at most one push in any
	// window. Default 30 seconds.
	Window time.Duration
	// PushTimeout bounds one push. Default 10 seconds.
	PushTimeout time.Duration
	// Workers is the size of the send pool. Default 8.
	Workers int
	// Queue is how many pushes may wait for a worker. Default 1024.
	Queue int
	// Subject returns the VAPID "sub" claim; see SubjectClaim. May be nil.
	Subject func() string
	// Client sends the pushes. Default netguard's Public client, which
	// honours the node's proxy mode and refuses private addresses. Redirects
	// are never followed.
	Client *http.Client
	Logger *slog.Logger
	Now    func() time.Time
}

// Hub turns message arrivals into coalesced, contentless pushes. An arrival
// hook never waits on it: it hands (owner, scope) to a buffered channel and
// returns, and the hub's own goroutine does the subscription lookups.
type Hub struct {
	store  *Store
	opts   Options
	client *http.Client

	ctx    context.Context // ends when Close begins; in-flight sends use it
	cancel context.CancelFunc

	mu     sync.Mutex
	states map[string]*deviceState
	closed bool

	arrivals chan arrival
	jobs     chan *deviceState
	wg       sync.WaitGroup
}

// NewHub starts a hub with its worker pool over store. Close stops it.
func NewHub(store *Store, opts Options) *Hub {
	if opts.Window <= 0 {
		opts.Window = DefaultWindow
	}
	if opts.PushTimeout <= 0 {
		opts.PushTimeout = DefaultPushTimeout
	}
	if opts.Workers <= 0 {
		opts.Workers = defaultWorkers
	}
	if opts.Queue <= 0 {
		opts.Queue = defaultQueue
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	h := &Hub{
		store: store, opts: opts, client: newPushClient(opts),
		states:   make(map[string]*deviceState),
		arrivals: make(chan arrival, defaultArrivals),
		jobs:     make(chan *deviceState, opts.Queue),
	}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	for i := 0; i < opts.Workers; i++ {
		h.wg.Add(1)
		go h.worker()
	}
	h.wg.Add(1)
	go h.run()
	return h
}

// NodePublicKey is the node's VAPID public key.
func (h *Hub) NodePublicKey() string { return h.store.NodePublicKey() }

// Close stops scheduling and returns within 3 seconds whatever is queued.
// Queued pushes not yet started are dropped and counted as shed; in-flight
// sends are cancelled through the context their requests use. The last-used
// times are written until a 2 second deadline; what is not written is lost.
func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	for _, st := range h.states {
		if st.timer != nil {
			st.timer.Stop()
		}
	}
	close(h.jobs)
	h.mu.Unlock()
	h.cancel()
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(closeWaitBudget):
	}
	ctx, cancel := context.WithTimeout(context.Background(), flushBudget)
	defer cancel()
	return h.store.FlushContext(ctx)
}

// Window is the coalescing window.
func (h *Hub) Window() time.Duration { return h.opts.Window }

// Store is the hub's subscription store, for the owner routes.
func (h *Hub) Store() *Store { return h.store }

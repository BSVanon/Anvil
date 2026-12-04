package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
)

// Feed streams (the SSE form of GET /f/{id}). A stream is bounded node-wide,
// per feed, per client address and per member secret. The client key and the
// secret digest live only in these in-memory counters: never logged, never
// stored.
//
// A watcher re-checks the secret every feedStreamRecheck, so a revoked,
// expired or suspended reader is disconnected within that time whether the
// stream is idle or still sending its backlog: when the check fails the
// stream stops, and a write blocked on a slow reader is cut by expiring its
// write deadline. Vars, not consts, so tests can change them.
const feedStreamRecheckDefault = 500 * time.Millisecond

var (
	feedStreamRecheck    = feedStreamRecheckDefault
	feedMaxStreamsNode   = 5000
	feedMaxStreamsFeed   = 1000
	feedMaxStreamsClient = 64
	feedMaxStreamsSecret = 4
	liveFeedStreamCount  = struct {
		sync.Mutex
		total     int
		perFeed   map[string]int
		perClient map[string]int
		perSecret map[[sha256.Size]byte]int
	}{perFeed: make(map[string]int), perClient: make(map[string]int), perSecret: make(map[[sha256.Size]byte]int)}
)

func acquireFeedStream(feed, client string, secret [sha256.Size]byte) (release func(), ok bool) {
	c := &liveFeedStreamCount
	c.Lock()
	defer c.Unlock()
	if c.total >= feedMaxStreamsNode || c.perFeed[feed] >= feedMaxStreamsFeed ||
		c.perClient[client] >= feedMaxStreamsClient || c.perSecret[secret] >= feedMaxStreamsSecret {
		return nil, false
	}
	c.total++
	c.perFeed[feed]++
	c.perClient[client]++
	c.perSecret[secret]++
	return func() {
		c.Lock()
		defer c.Unlock()
		c.total--
		if c.perFeed[feed]--; c.perFeed[feed] <= 0 {
			delete(c.perFeed, feed)
		}
		if c.perClient[client]--; c.perClient[client] <= 0 {
			delete(c.perClient, client)
		}
		if c.perSecret[secret]--; c.perSecret[secret] <= 0 {
			delete(c.perSecret, secret)
		}
	}, true
}

// liveFeedStream is one open stream's state.
type liveFeedStream struct {
	w       http.ResponseWriter
	store   *capbox.Store
	id      string
	secret  string
	ctx     context.Context
	stopped chan struct{} // closed by the watcher when the secret stops being accepted
	cursor  uint64
}

func (st *liveFeedStream) mustStop() bool {
	select {
	case <-st.ctx.Done():
		return true
	case <-st.stopped:
		return true
	default:
		return false
	}
}

// watch re-checks the secret until the stream ends. When the check fails it
// stops the stream, then keeps a past write deadline on the connection until
// the handler is gone, so a write blocked on a slow reader returns at once.
func (st *liveFeedStream) watch(done <-chan struct{}) {
	tick := time.NewTicker(feedStreamRecheck)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-st.ctx.Done():
			return
		case <-tick.C:
		}
		if st.store.FeedAuthorize(st.id, st.secret) == nil {
			continue
		}
		close(st.stopped)
		rc := http.NewResponseController(st.w)
		for {
			_ = rc.SetWriteDeadline(time.Now())
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
}

// serveFeedStream sends the backlog from from, then posts as they arrive. It
// ends when the client leaves or when the secret stops being accepted
// (revoked, expired after a rotation, feed deleted, feed or owner suspended).
func (s *Server) serveFeedStream(w http.ResponseWriter, r *http.Request, store *capbox.Store, id, secret string, from uint64) {
	if _, ok := w.(http.Flusher); !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}
	release, ok := acquireFeedStream(id, s.messageStreamClientKey(r), sha256.Sum256([]byte(secret)))
	if !ok {
		w.Header().Set("Retry-After", "5")
		writeCodedError(w, http.StatusTooManyRequests, "ERR_FEED_STREAMS_BUSY", "Too many streams are open. Please retry later.")
		return
	}
	defer release()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	// Tell nginx (and any reverse proxy that honors it) not to buffer frames.
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if err := writeSSE(w, ""); err != nil {
		return
	}
	feedReadsServed.Inc()

	st := &liveFeedStream{w: w, store: store, id: id, secret: secret, ctx: r.Context(), stopped: make(chan struct{}), cursor: from}
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		st.watch(done)
	}()
	// The watcher uses the ResponseWriter, so it must be gone before the
	// handler returns.
	defer func() { close(done); <-exited }()

	ping := time.NewTicker(s.sseHeartbeat)
	defer ping.Stop()
	for st.round(ping) {
	}
}

// round sends what is new, then waits for a change, a ping or the end. It
// reports whether the stream goes on.
func (st *liveFeedStream) round(ping *time.Ticker) bool {
	// Take the wake channel before reading, so a post that lands during the
	// read still wakes the wait below.
	wake, unwatch := st.store.FeedWatch(st.id)
	defer unwatch()
	if !st.sendBacklog() {
		return false
	}
	for {
		select {
		case <-st.ctx.Done():
			return false
		case <-st.stopped:
			return false
		case <-wake:
			return true
		case <-ping.C:
			if err := writeSSE(st.w, ": ping\n\n"); err != nil {
				return false
			}
		}
	}
}

// sendBacklog sends every post at or after the cursor, a page at a time. The
// secret is checked after each page is read and before any of it is written,
// so no post made after a revoke is sent, and the stop signal is checked
// between writes, so a revoke ends a slow reader's stream too.
func (st *liveFeedStream) sendBacklog() bool {
	for {
		if st.mustStop() {
			return false
		}
		posts, more, err := st.store.FeedPosts(st.id, st.cursor)
		if err != nil {
			return false
		}
		if st.store.FeedAuthorize(st.id, st.secret) != nil {
			return false
		}
		for _, p := range posts {
			if st.mustStop() {
				return false
			}
			data, err := json.Marshal(p)
			if err != nil {
				continue
			}
			if err := writeSSE(st.w, "id: "+p.ID+"\ndata: "+string(data)+"\n\n"); err != nil {
				return false
			}
			if next, ok := capbox.SeqAfter(p.ID); ok {
				st.cursor = next
			}
		}
		if !more {
			return true
		}
	}
}

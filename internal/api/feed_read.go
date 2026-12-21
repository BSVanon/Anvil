package api

import (
	"net/http"
	"strconv"
	"strings"
)

// The public feed read: GET /f/{id}?since=<unix seconds>, no login. The read
// secret travels in a header (never the query string) so it never lands in an
// access log's request line. The same path with Accept: text/event-stream is
// a stream: the backlog, then posts as they arrive.
const (
	feedLastEventHeader = "Last-Event-ID"

	// feedRefusedBody is the one answer for an unknown feed, a wrong or
	// missing secret, a revoked secret, an expired rotated secret and a
	// suspended feed or owner. A fixed byte string, so every refusal is
	// byte-identical.
	feedRefusedBody = `{"status":"error","code":"ERR_FEED_REFUSED","description":"The feed refused the read.","error":"The feed refused the read."}`
)

// feedCORS answers the preflight for the feed read route. It allows the
// capability header the shared cors() helper does not list. The route never
// uses cookie credentials.
func feedCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Accept, "+queueSecretHeader+", "+feedLastEventHeader)
		h.Set("Access-Control-Expose-Headers", "Retry-After")
		h.Set("Cache-Control", "no-store")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// The route scans (x402 catalog, release props) read the wrapper calls in
// each Handle call, so both patterns spell them out. They share the
// messagebox limiter.
func (s *Server) registerFeedReadRoutes() {
	s.mux.Handle("GET /f/{id}", feedCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handleFeedRead))))
	s.mux.Handle("OPTIONS /f/{id}", feedCORS(messageboxRateLimit(s.messageboxLimiter, http.HandlerFunc(s.handleFeedRead))))
}

// handleFeedRead serves posts to a member. Nothing about the request
// (address, headers, secret) is logged or stored, and the answer carries
// nothing about members.
func (s *Server) handleFeedRead(w http.ResponseWriter, r *http.Request) {
	store := s.feedStore()
	if store == nil {
		writeFeedsDisabled(w)
		return
	}
	id, secret := r.PathValue("id"), r.Header.Get(queueSecretHeader)
	if store.FeedAuthorize(id, secret) != nil {
		writeFeedRefused(w)
		return
	}
	since := int64(0)
	if raw := r.URL.Query().Get("since"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_FEED_REQUEST", "since must be unix seconds.")
			return
		}
		since = v
	}
	stream := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	after := r.URL.Query().Get("after")
	if after == "" && stream {
		after = r.Header.Get(feedLastEventHeader)
	}
	from, ok := feedStartSeq(since, after)
	if !ok {
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_FEED_REQUEST", "after is invalid.")
		return
	}
	if stream {
		s.serveFeedStream(w, r, store, id, secret, from)
		return
	}
	posts, more, err := store.FeedPosts(id, from)
	if err != nil {
		writeFeedRefused(w)
		return
	}
	feedReadsServed.Inc()
	writeJSON(w, http.StatusOK, feedPostsAnswer(posts, more))
}

// writeFeedRefused writes the one refusal. The headers set before it (CORS,
// Cache-Control) are the same for every read.
func writeFeedRefused(w http.ResponseWriter) {
	feedReadsRefused.Inc()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(feedRefusedBody))
}

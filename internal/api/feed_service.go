package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/counters"
)

// Feeds (internal/capbox, the feed kind): one owner posts ciphertext and many
// members read it, each with a read secret of their own, over plain GET or
// SSE and without logging in. Posts are never gossiped or forwarded.
//
// Routes:
//
//	GET /f/{id}        public; the read secret in X-Anvil-Capability (feed_read.go)
//	POST /feeds/*      owner routes over BRC-31 (feed_owner.go, feed_posts_owner.go)
//	/admin/boxes*      operator suspend, resume and list (queue_admin.go); a
//	                   feed ID suspends like a queue ID

var (
	feedPostsStored = counters.Register(counters.Spec{
		Name: "feed_posts_stored", Public: true,
		Help: "feed posts stored for a feed owner",
	})
	feedReadsServed = counters.Register(counters.Spec{
		Name: "feed_reads_served", Public: true,
		Help: "feed reads served (a page or a stream) to a member",
	})
	feedReadsRefused = counters.Register(counters.Spec{
		Name: "feed_reads_refused",
		Help: "feed reads refused for any reason (operator only)",
	})
)

// feedStore returns the capability box store when the feed kind is on, else
// nil.
func (s *Server) feedStore() *capbox.Store {
	if store := s.queueStore(); store != nil && store.FeedsEnabled() {
		return store
	}
	return nil
}

func writeFeedsDisabled(w http.ResponseWriter) {
	writeCodedError(w, http.StatusNotFound, "ERR_FEEDS_DISABLED", "Feeds are not enabled on this node.")
}

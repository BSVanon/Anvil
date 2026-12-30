package main

import (
	"encoding/hex"
	"log"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// openQueues opens the capability box store at <data_dir>/capbox when
// [capbox] is enabled, or returns nil when it is off (the routes then answer
// ERR_QUEUES_DISABLED). The store closes after the API server, which is
// registered later and so cleaned up first.
func (rt *nodeRuntime) openQueues(payeeScriptHex string) *capbox.Store {
	c := rt.cfg.Capbox
	if !c.Enabled {
		warnFeedsWithoutCapbox(rt.cfg.Feeds.Enabled, log.Printf)
		return nil
	}
	payeeScript, _ := hex.DecodeString(payeeScriptHex)
	store, err := capbox.Open(filepath.Join(rt.cfg.Node.DataDir, "capbox"), capbox.Options{
		RotationGrace:     time.Duration(c.RotationGraceSeconds) * time.Second,
		MaxBoxesPerOwner:  c.MaxBoxesPerOwner,
		OwnerMaxBytes:     c.OwnerMaxBytes,
		BoxRatePerMinute:  c.BoxRatePerMinute,
		BoxMaxMessages:    c.BoxMaxMessages,
		BoxMaxBytes:       c.BoxMaxBytes,
		DefaultMessageBox: c.DefaultMessageBox,

		PoolsPerOwner: c.PoolsPerOwner, PoolMaxItems: c.PoolMaxItems, PoolMaxItemBytes: c.PoolMaxItemBytes,
		PoolClaimsPerMinute: c.PoolClaimsPerMinute, PoolClaimsPerIPPerMinute: c.PoolClaimsPerIPPerMinute,
		PoolOwnerMaxBytes: c.PoolOwnerMaxBytes, PoolMaxStoreBytes: c.PoolMaxStoreBytes,
		TollQuoteTTL:        time.Duration(c.TollQuoteTTLSeconds) * time.Second,
		TollQuotesPerMinute: c.TollQuotesPerQueuePerMinute, TollQuotesPerIPPerMinute: c.TollQuotesPerIPPerMinute,
		TollForbiddenScript: payeeScript, TollMaxBindings: c.TollMaxBindings,
		TollMaxBindingsPerOwner: c.TollMaxBindingsPerOwner,
	})
	if err != nil {
		fatalError("capability box store open failed. Check node.data_dir and capbox settings", err)
	}
	rt.addCleanup(func() { _ = store.Close() })
	rt.openFeeds(store)
	return store
}

// warnFeedsWithoutCapbox logs the one boot warning for feeds that are on while
// the capability box store they live in is off: the feed routes then answer
// ERR_FEEDS_DISABLED and nothing is served.
func warnFeedsWithoutCapbox(feedsEnabled bool, logf func(format string, args ...any)) {
	if feedsEnabled {
		logf("feeds are enabled but capbox is off: feeds need [capbox] enabled = true, so no feed is served")
	}
}

// feedTrimInterval is how often feed retention is applied to feeds that have
// stopped receiving posts.
const feedTrimInterval = 5 * time.Minute

// openFeeds turns the feed kind on, on the capability box store, when [feeds]
// is enabled, and starts the retention sweep.
func (rt *nodeRuntime) openFeeds(store *capbox.Store) {
	f := rt.cfg.Feeds
	if !f.Enabled {
		return
	}
	store.SetFeeds(capbox.FeedOptions{
		MaxFeedsPerOwner:  f.MaxFeedsPerOwner,
		MaxMembersPerFeed: f.MaxMembersPerFeed,
		MaxPostBytes:      f.MaxPostBytes,
		MaxPostAgeSeconds: f.MaxPostAgeSeconds,
		MaxPostsPerFeed:   f.MaxPostsPerFeed,
		MaxBytesPerFeed:   f.MaxBytesPerFeed,
		MaxStoreBytes:     f.MaxStoreBytes,
	})
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(feedTrimInterval)
		defer tick.Stop()
		for {
			if _, err := store.TrimFeeds(); err != nil {
				log.Printf("feed retention sweep: %s", netguard.ErrorClass(err))
			}
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
	// Cleanups run last-registered first: the sweep stops before the store closes.
	rt.addCleanup(func() { close(stop); <-done })
}

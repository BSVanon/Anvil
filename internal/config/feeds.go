package config

import "fmt"

// FeedsConfig is the [feeds] table: feeds an owner creates on this node, one
// writer posting ciphertext and many members reading it with read secrets of
// their own. Feeds live in the capability box store (see [capbox]). The
// per-feed values are the defaults a new feed gets and the ceilings its owner
// may lower them to.
type FeedsConfig struct {
	// Enabled serves the feed routes (GET /f/{id} and the /feeds/* owner
	// routes). Default true. Off, they answer ERR_FEEDS_DISABLED.
	Enabled bool `toml:"enabled"`
	// MaxFeedsPerOwner bounds the feeds one owner holds. Default 16.
	MaxFeedsPerOwner int `toml:"max_feeds_per_owner"`
	// MaxMembersPerFeed bounds the members (read secrets) of one feed.
	// Default 256.
	MaxMembersPerFeed int `toml:"max_members_per_feed"`
	// MaxPostBytes bounds one post's ciphertext. Default 65536, at most 262144.
	MaxPostBytes int `toml:"max_post_bytes"`
	// MaxPostAgeSeconds is the default and the ceiling of how long a feed
	// keeps a post. Default 604800 (7 days).
	MaxPostAgeSeconds int64 `toml:"max_post_age_seconds"`
	// MaxPostsPerFeed is the default and the ceiling of the posts a feed
	// keeps. Default 1000.
	MaxPostsPerFeed int `toml:"max_posts_per_feed"`
	// MaxBytesPerFeed is the default and the ceiling of the ciphertext bytes a
	// feed keeps. Default 8 MiB.
	MaxBytesPerFeed int64 `toml:"max_bytes_per_feed"`
	// MaxStoreBytes caps the ciphertext bytes all feeds on the node hold. A
	// post that would pass it is refused with ERR_FEED_STORE_FULL; lowering
	// it refuses new posts and keeps stored ones until retention. Default
	// 1 GiB.
	MaxStoreBytes int64 `toml:"max_store_bytes"`
}

func defaultFeedsConfig() FeedsConfig {
	return FeedsConfig{
		Enabled: true, MaxFeedsPerOwner: 16, MaxMembersPerFeed: 256, MaxPostBytes: 64 << 10,
		MaxPostAgeSeconds: 7 * 24 * 3600, MaxPostsPerFeed: 1000, MaxBytesPerFeed: 8 << 20,
		MaxStoreBytes: 1 << 30,
	}
}

func finalizeFeeds(c *FeedsConfig) error {
	checks := []struct {
		key      string
		value    int64
		min, max int64
	}{
		{"max_feeds_per_owner", int64(c.MaxFeedsPerOwner), 1, 10000},
		{"max_members_per_feed", int64(c.MaxMembersPerFeed), 1, 100000},
		{"max_post_bytes", int64(c.MaxPostBytes), 1, 256 << 10},
		{"max_post_age_seconds", c.MaxPostAgeSeconds, 60, 365 * 24 * 3600},
		{"max_posts_per_feed", int64(c.MaxPostsPerFeed), 1, 1000000},
		{"max_bytes_per_feed", c.MaxBytesPerFeed, 1 << 20, 1 << 36},
		{"max_store_bytes", c.MaxStoreBytes, 1 << 20, 1 << 44},
	}
	for _, check := range checks {
		if check.value < check.min || check.value > check.max {
			return fmt.Errorf("feeds.%s must be from %d through %d, got %d", check.key, check.min, check.max, check.value)
		}
	}
	if c.MaxBytesPerFeed < int64(c.MaxPostBytes) {
		return fmt.Errorf("feeds.max_bytes_per_feed must be at least feeds.max_post_bytes")
	}
	return nil
}

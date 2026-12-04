package config

import (
	"strings"
	"testing"
)

func TestFeedsDefaults(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Feeds != defaultFeedsConfig() {
		t.Fatalf("defaults = %+v", cfg.Feeds)
	}
	f := cfg.Feeds
	if !f.Enabled || f.MaxFeedsPerOwner != 16 || f.MaxMembersPerFeed != 256 || f.MaxPostBytes != 65536 ||
		f.MaxPostAgeSeconds != 604800 || f.MaxPostsPerFeed != 1000 || f.MaxBytesPerFeed != 8<<20 || f.MaxStoreBytes != 1<<30 {
		t.Fatalf("defaults = %+v", f)
	}
}

func TestFeedsSettingsAndBounds(t *testing.T) {
	doc := strings.Join([]string{
		"[feeds]",
		"enabled = false",
		"max_feeds_per_owner = 4",
		"max_members_per_feed = 10",
		"max_post_bytes = 1024",
		"max_post_age_seconds = 3600",
		"max_posts_per_feed = 50",
		"max_bytes_per_feed = 2097152",
		"max_store_bytes = 4194304",
	}, "\n")
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	f := cfg.Feeds
	if f.Enabled || f.MaxFeedsPerOwner != 4 || f.MaxMembersPerFeed != 10 || f.MaxPostBytes != 1024 ||
		f.MaxPostAgeSeconds != 3600 || f.MaxPostsPerFeed != 50 || f.MaxBytesPerFeed != 2<<20 || f.MaxStoreBytes != 4<<20 {
		t.Fatalf("parsed = %+v", f)
	}
	for _, bad := range []string{
		"max_feeds_per_owner = 0",
		"max_members_per_feed = 100001",
		"max_post_bytes = 262145",
		"max_post_bytes = 0",
		"max_post_age_seconds = 59",
		"max_post_age_seconds = 31536001",
		"max_posts_per_feed = 0",
		"max_bytes_per_feed = 1024",
		"max_store_bytes = 1024",
		"max_store_bytes = 17592186044417",
	} {
		_, err := Parse([]byte("[feeds]\n" + bad))
		if err == nil || !strings.Contains(err.Error(), "feeds.") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

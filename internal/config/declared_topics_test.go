package config

import "testing"

func TestDeclaredTopicDefaultsAndBounds(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Overlay.TopicMaxBytes != 256<<20 || cfg.Overlay.TopicQuotaWarnPercent != 80 || len(cfg.Overlay.BuiltinTopics) != 5 {
		t.Fatalf("declared topic defaults = %+v", cfg.Overlay)
	}
	if _, err := Parse([]byte("[overlay]\nbuiltin_topics = [\"tm_unknown\"]\n")); err == nil {
		t.Fatal("unknown built-in topic was accepted")
	}
	if _, err := Parse([]byte("[overlay]\ntopic_max_bytes = 1\n")); err == nil {
		t.Fatal("undersized declared quota was accepted")
	}
	if _, err := Parse([]byte("[overlay]\nbuiltin_topics = []\ntopic_max_bytes = 16777216\n")); err != nil {
		t.Fatalf("empty built-ins/minimum quota: %v", err)
	}
	for _, raw := range []string{"49", "100"} {
		if _, err := Parse([]byte("[overlay]\ntopic_quota_warn_percent = " + raw + "\n")); err == nil {
			t.Fatalf("out-of-range quota warning percentage %s was accepted", raw)
		}
	}
	for _, raw := range []string{"50", "99"} {
		if _, err := Parse([]byte("[overlay]\ntopic_quota_warn_percent = " + raw + "\n")); err != nil {
			t.Fatalf("in-range quota warning percentage %s: %v", raw, err)
		}
	}
}

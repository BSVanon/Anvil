package config

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestCapboxTollQuoteDefaultsBoundsAndSettingsSurface(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Capbox.TollQuoteTTLSeconds != 300 || cfg.Capbox.TollQuotesPerQueuePerMinute != 60 ||
		cfg.Capbox.TollQuotesPerIPPerMinute != 20 || cfg.Capbox.TollMaxBindings != 100000 || cfg.Capbox.TollMaxBindingsPerOwner != 2000 {
		t.Fatalf("toll quote defaults = %+v", cfg.Capbox)
	}
	for _, bad := range []string{
		"toll_quote_ttl_seconds = 0", "toll_quote_ttl_seconds = 3601",
		"toll_quotes_per_queue_per_minute = 0", "toll_quotes_per_queue_per_minute = 6001",
		"toll_quotes_per_ip_per_minute = 0", "toll_quotes_per_ip_per_minute = 6001",
		"toll_max_bindings = 999", "toll_max_bindings = 10000001",
		"toll_max_bindings_per_owner = 0", "toll_max_bindings_per_owner = -1", "toll_max_bindings_per_owner = 10000001",
	} {
		if _, err := Parse([]byte("[capbox]\n" + bad + "\n")); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	known := map[string]bool{}
	for _, key := range settings.KnownKeys(Config{}) {
		known[key.Name] = true
	}
	for _, key := range []string{
		"capbox.toll_quote_ttl_seconds", "capbox.toll_quotes_per_queue_per_minute",
		"capbox.toll_quotes_per_ip_per_minute", "capbox.toll_max_bindings", "capbox.toll_max_bindings_per_owner",
	} {
		if !known[key] {
			t.Errorf("%s is not settable", key)
		}
	}
}

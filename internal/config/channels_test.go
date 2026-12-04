package config

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestChannelSettingsDefaultsAndKnownKeys(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Channels.Enabled || cfg.Channels.CloseMarginBlocks != 144 || cfg.Channels.DefaultLockBlocks != 1008 || cfg.Channels.MaxLockBlocks != 8640 || cfg.Channels.MinFeeSatoshis != 100 {
		t.Fatalf("channel defaults = %+v", cfg.Channels)
	}
	found := map[string]bool{}
	for _, key := range settings.KnownKeys(Config{}) {
		found[key.Name] = true
	}
	for _, key := range []string{"channels.enabled", "channels.close_margin_blocks", "channels.default_lock_blocks", "channels.max_lock_blocks", "channels.min_fee_sats"} {
		if !found[key] {
			t.Errorf("settings API and --set do not know %s", key)
		}
	}
	for _, assignment := range []string{
		"channels.enabled=true", "channels.close_margin_blocks=10", "channels.default_lock_blocks=26",
		"channels.max_lock_blocks=100", "channels.min_fee_sats=1",
	} {
		if _, err := settings.ParseAssignment(Config{}, assignment); err != nil {
			t.Errorf("--set/settings assignment %q: %v", assignment, err)
		}
	}
}

func TestChannelSettingsValidateMinimumLockInvariant(t *testing.T) {
	for name, input := range map[string]string{
		"zero margin":        "close_margin_blocks = 0\n",
		"short default lock": "close_margin_blocks = 100\ndefault_lock_blocks = 205\n",
		"max below default":  "default_lock_blocks = 1000\nmax_lock_blocks = 999\n",
		"zero fee":           "min_fee_sats = 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte("[channels]\n" + input))
			if err == nil || !strings.Contains(err.Error(), "channels.") {
				t.Fatalf("got %v", err)
			}
		})
	}
	cfg, err := Parse([]byte("[channels]\nenabled = true\nclose_margin_blocks = 10\ndefault_lock_blocks = 26\nmax_lock_blocks = 100\nmin_fee_sats = 1\n"))
	if err != nil || !cfg.Channels.Enabled {
		t.Fatalf("boundary settings: %+v, %v", cfg, err)
	}
}
